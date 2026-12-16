package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ===== 工作状态（线程 / todo / 摘要版本）常量 =====
var TodoStatuses = []string{"pending", "in_progress", "done", "cancelled"}

var TodoStatusLabels = map[string]string{
	"pending":     "待处理",
	"in_progress": "进行中",
	"done":        "已完成",
	"cancelled":   "已取消",
}

const (
	SourceModelCompress = "model_compress"
	SourceModelEdit     = "model_edit"
	SourceUserEdit      = "user_edit"
	SourceLegacyImport  = "legacy_import"

	SummaryMaxChars     = 60000
	TodoMaxContentChars = 4000
	TodoMaxItems        = 500
	SummaryKeepVersions = 20
)

// WorkStateError 工作状态（todo / 摘要）操作错误，带稳定错误 code 与附加字段。
type WorkStateError struct {
	Message string
	Code    string
	Extra   map[string]any
}

func (e *WorkStateError) Error() string { return e.Message }

func newWorkStateError(message, code string, extra map[string]any) *WorkStateError {
	if extra == nil {
		extra = map[string]any{}
	}
	return &WorkStateError{Message: message, Code: code, Extra: extra}
}

// VersionConflict 版本冲突错误（code=version_conflict，带 current_version）。
type VersionConflict struct {
	Message         string
	CurrentVersion  int
	ExpectedVersion int
	HasExpected     bool
}

func (e *VersionConflict) Error() string { return e.Message }

// WorkStateErrorFrom 构造工作状态错误（供工具层等外部包使用）。
func WorkStateErrorFrom(message, code string, extra map[string]any) *WorkStateError {
	return newWorkStateError(message, code, extra)
}

// NewVersionConflictError 构造带期望版本号的冲突错误。
func NewVersionConflictError(current, expected int) *VersionConflict {
	e := expected
	return newVersionConflict(current, &e)
}

func newVersionConflict(current int, expected *int) *VersionConflict {
	msg := fmt.Sprintf("版本冲突：当前版本为 %d", current)
	vc := &VersionConflict{Message: msg, CurrentVersion: current}
	if expected != nil {
		vc.ExpectedVersion = *expected
		vc.HasExpected = true
		msg += fmt.Sprintf("，提交基于版本 %d", *expected)
		vc.Message = msg
	}
	return vc
}

func tsOrNil(ns sql.NullString) any {
	if ns.Valid {
		return ns.String
	}
	return nil
}

func pyStr(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		if x {
			return "True"
		}
		return "False"
	default:
		b, err := json.Marshal(x)
		if err == nil {
			return string(b)
		}
		return fmt.Sprint(x)
	}
}

func withSQLiteTx(fn func(tx *sql.Tx) error) error {
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return fmt.Errorf("SQLite 未初始化")
	}
	tx, err := sqliteDB.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func metaGetTx(tx *sql.Tx, key string) (string, bool) {
	var v string
	err := tx.QueryRow("SELECT value FROM sync_meta WHERE key=?", key).Scan(&v)
	return v, err == nil
}

func metaSetTx(tx *sql.Tx, key, value string) error {
	_, err := tx.Exec(
		"INSERT INTO sync_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
		key, value)
	return err
}

// ===== 工作线程 / 会话关联 =====

type sessionWorkRow struct {
	SessionID            string
	ThreadID             string
	PinnedSummaryVersion sql.NullInt64
	PinnedAt             sql.NullString
	Rev                  int
	Synced               int
}

func (sw sessionWorkRow) toMap() map[string]any {
	var pinned any
	if sw.PinnedSummaryVersion.Valid {
		pinned = int(sw.PinnedSummaryVersion.Int64)
	}
	return map[string]any{
		"session_id":             sw.SessionID,
		"thread_id":              sw.ThreadID,
		"pinned_summary_version": pinned,
		"pinned_at":              tsOrNil(sw.PinnedAt),
		"rev":                    sw.Rev,
		"synced":                 sw.Synced,
	}
}

func querySessionWorkTx(tx *sql.Tx, sessionID string) (*sessionWorkRow, error) {
	var sw sessionWorkRow
	err := tx.QueryRow(
		"SELECT session_id, thread_id, pinned_summary_version, pinned_at, rev, synced "+
			"FROM session_work WHERE session_id=?", sessionID).
		Scan(&sw.SessionID, &sw.ThreadID, &sw.PinnedSummaryVersion, &sw.PinnedAt, &sw.Rev, &sw.Synced)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sw, nil
}

func ensureThreadTx(tx *sql.Tx, threadID string) (string, error) {
	if threadID == "" {
		threadID = uid()
	}
	var one string
	err := tx.QueryRow("SELECT thread_id FROM work_threads WHERE thread_id=?", threadID).Scan(&one)
	if err == sql.ErrNoRows {
		_, err = tx.Exec(
			"INSERT INTO work_threads (thread_id, todo_version, rev, synced) VALUES (?,0,0,0)",
			threadID)
		return threadID, err
	}
	if err != nil {
		return "", err
	}
	return threadID, nil
}

func ensureSessionWorkTx(tx *sql.Tx, sessionID, threadID string, pinned *int) (map[string]any, error) {
	if existing, err := querySessionWorkTx(tx, sessionID); err != nil {
		return nil, err
	} else if existing != nil {
		return existing.toMap(), nil
	}
	threadID, err := ensureThreadTx(tx, threadID)
	if err != nil {
		return nil, err
	}
	var pinnedVal any
	if pinned != nil {
		pinnedVal = *pinned
	}
	if _, err := tx.Exec(
		"INSERT INTO session_work (session_id, thread_id, pinned_summary_version, pinned_at, rev, synced) "+
			"VALUES (?,?,?,CASE WHEN ? IS NULL THEN NULL ELSE CURRENT_TIMESTAMP END,1,0)",
		sessionID, threadID, pinnedVal, pinnedVal); err != nil {
		return nil, err
	}
	sw, err := querySessionWorkTx(tx, sessionID)
	if err != nil || sw == nil {
		return nil, err
	}
	return sw.toMap(), nil
}

// EnsureSessionWork 取会话的线程关联；没有则创建新线程（或关联到指定 thread_id）。
func EnsureSessionWork(sessionID string, threadID *string, pinnedSummaryVersion *int) (map[string]any, error) {
	if sessionID == "" {
		return nil, nil
	}
	tid := ""
	if threadID != nil {
		tid = *threadID
	}
	var out map[string]any
	err := withSQLiteTx(func(tx *sql.Tx) error {
		existing, err := querySessionWorkTx(tx, sessionID)
		if err != nil {
			return err
		}
		if existing != nil {
			out = existing.toMap()
			return nil
		}
		out, err = ensureSessionWorkTx(tx, sessionID, tid, pinnedSummaryVersion)
		return err
	})
	if err != nil {
		return nil, err
	}
	go SyncPending(nil)
	return out, nil
}

// GetSessionWork 查询会话的线程关联。
func GetSessionWork(sessionID string) map[string]any {
	if sessionID == "" {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return nil
	}
	tx, err := sqliteDB.Begin()
	if err != nil {
		return nil
	}
	defer tx.Rollback()
	sw, err := querySessionWorkTx(tx, sessionID)
	if err != nil || sw == nil {
		return nil
	}
	return sw.toMap()
}

// GetThreadIDForSession 取会话的线程 id；没有且 create=true 时创建。
func GetThreadIDForSession(sessionID string, create bool) string {
	work := GetSessionWork(sessionID)
	if work != nil {
		if tid, _ := work["thread_id"].(string); tid != "" {
			return tid
		}
	}
	if !create {
		return ""
	}
	work, err := EnsureSessionWork(sessionID, nil, nil)
	if err != nil || work == nil {
		return ""
	}
	tid, _ := work["thread_id"].(string)
	return tid
}

// SetSessionPinnedSummary 更新会话固定的摘要版本（version<=0 视为清空）。
func SetSessionPinnedSummary(sessionID string, version int) {
	if sessionID == "" {
		return
	}
	_ = withSQLiteTx(func(tx *sql.Tx) error {
		var v any
		if version > 0 {
			v = version
		}
		_, err := tx.Exec(
			"UPDATE session_work SET pinned_summary_version=?, pinned_at=CURRENT_TIMESTAMP, "+
				"rev=rev+1, synced=0 WHERE session_id=?", v, sessionID)
		return err
	})
	go SyncPending(nil)
}

// ===== Todo =====

type todoRow struct {
	UID         string
	ThreadID    string
	Number      int
	Content     string
	Status      string
	Position    int
	CreatedAt   sql.NullString
	UpdatedAt   sql.NullString
	CompletedAt sql.NullString
	DeletedAt   sql.NullString
	Rev         int
	Synced      int
}

func scanTodoRows(tx *sql.Tx, query string, args ...any) ([]todoRow, error) {
	rows, err := tx.Query(
		"SELECT uid, thread_id, number, content, status, position, created_at, updated_at, "+
			"completed_at, deleted_at, rev, synced FROM todo_items "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []todoRow
	for rows.Next() {
		var r todoRow
		if err := rows.Scan(&r.UID, &r.ThreadID, &r.Number, &r.Content, &r.Status, &r.Position,
			&r.CreatedAt, &r.UpdatedAt, &r.CompletedAt, &r.DeletedAt, &r.Rev, &r.Synced); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func todoPublic(r todoRow, includeDeleted bool) map[string]any {
	m := map[string]any{
		"uid":          r.UID,
		"id":           fmt.Sprintf("#%d", r.Number),
		"number":       r.Number,
		"content":      r.Content,
		"status":       r.Status,
		"position":     r.Position,
		"created_at":   tsOrNil(r.CreatedAt),
		"updated_at":   tsOrNil(r.UpdatedAt),
		"completed_at": tsOrNil(r.CompletedAt),
	}
	if includeDeleted {
		m["deleted_at"] = tsOrNil(r.DeletedAt)
	}
	return m
}

func todoLookupTx(tx *sql.Tx, threadID string, identifier any) (*todoRow, error) {
	ident := strings.TrimSpace(pyStr(identifier))
	if ident == "" {
		return nil, nil
	}
	identNum := ident
	if strings.HasPrefix(ident, "#") {
		identNum = ident[1:]
	}
	var row *todoRow
	if n, err := strconv.Atoi(identNum); err == nil {
		rows, err := scanTodoRows(tx,
			"WHERE thread_id=? AND number=? AND deleted_at IS NULL", threadID, n)
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			r := rows[0]
			row = &r
		}
	}
	if row == nil {
		rows, err := scanTodoRows(tx,
			"WHERE thread_id=? AND uid=? AND deleted_at IS NULL", threadID, ident)
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			r := rows[0]
			row = &r
		}
	}
	return row, nil
}

func todoCountsTx(tx *sql.Tx, threadID string) (map[string]int, error) {
	counts := map[string]int{}
	for _, s := range TodoStatuses {
		counts[s] = 0
	}
	total := 0
	rows, err := tx.Query(
		"SELECT status, COUNT(*) FROM todo_items WHERE thread_id=? AND deleted_at IS NULL GROUP BY status",
		threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		if _, ok := counts[status]; ok {
			counts[status] = n
		}
		total += n
	}
	counts["total"] = total
	counts["active"] = counts["pending"] + counts["in_progress"]
	return counts, nil
}

func getThreadTodoVersionTx(tx *sql.Tx, threadID string) (int, error) {
	var v int
	err := tx.QueryRow("SELECT todo_version FROM work_threads WHERE thread_id=?", threadID).Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return v, err
}

// GetThread 取线程记录。
func GetThread(threadID string) map[string]any {
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return nil
	}
	var tid string
	var todoVersion, rev, synced int
	var createdAt, updatedAt sql.NullString
	err := sqliteDB.QueryRow(
		"SELECT thread_id, todo_version, rev, created_at, updated_at, synced FROM work_threads WHERE thread_id=?",
		threadID).Scan(&tid, &todoVersion, &rev, &createdAt, &updatedAt, &synced)
	if err != nil {
		return nil
	}
	return map[string]any{
		"thread_id": tid, "todo_version": todoVersion, "rev": rev,
		"created_at": tsOrNil(createdAt), "updated_at": tsOrNil(updatedAt), "synced": synced,
	}
}

// GetTodoVersion 取线程 todo 版本。
func GetTodoVersion(threadID string) int {
	if t := GetThread(threadID); t != nil {
		if v, ok := t["todo_version"].(int); ok {
			return v
		}
	}
	return 0
}

// ListTodoItems 列出线程 todo（含版本与计数）。
func ListTodoItems(threadID string, includeDeleted bool) map[string]any {
	items := make([]map[string]any, 0)
	counts := map[string]int{}
	version := 0
	mu.Lock()
	if sqliteDB != nil {
		tx, err := sqliteDB.Begin()
		if err == nil {
			query := "WHERE thread_id=? AND deleted_at IS NULL ORDER BY position, number"
			if includeDeleted {
				query = "WHERE thread_id=? ORDER BY position, number"
			}
			rows, err := scanTodoRows(tx, query, threadID)
			if err == nil {
				for _, r := range rows {
					items = append(items, todoPublic(r, includeDeleted))
				}
			}
			if c, err := todoCountsTx(tx, threadID); err == nil {
				counts = c
			}
			if v, err := getThreadTodoVersionTx(tx, threadID); err == nil {
				version = v
			}
			_ = tx.Rollback()
		}
	}
	mu.Unlock()
	return map[string]any{
		"kind":      "todo",
		"thread_id": threadID,
		"version":   version,
		"items":     items,
		"counts":    counts,
	}
}

// AddTodoItems 批量增加 todo：单事务递增线程版本，每个新项 rev=新版本。
func AddTodoItems(threadID string, contents any, baseVersion *int) (map[string]any, error) {
	var list []any
	switch v := contents.(type) {
	case []any:
		list = v
	case []map[string]any:
		for _, it := range v {
			list = append(list, it)
		}
	case map[string]any:
		list = []any{v}
	case string:
		list = []any{v}
	}
	var normalized []string
	for _, c := range list {
		var text string
		switch v := c.(type) {
		case map[string]any:
			if s, ok := v["content"].(string); ok {
				text = strings.TrimSpace(s)
			}
		case string:
			text = strings.TrimSpace(v)
		}
		if text == "" {
			return nil, newWorkStateError("待办内容不能为空", "empty", nil)
		}
		if utf8.RuneCountInString(text) > TodoMaxContentChars {
			return nil, newWorkStateError(
				fmt.Sprintf("单条待办内容超过上限 %d 字符", TodoMaxContentChars),
				"too_long", map[string]any{"limit": TodoMaxContentChars})
		}
		normalized = append(normalized, text)
	}
	if len(normalized) == 0 {
		return nil, newWorkStateError("items 不能为空（每项需包含 content）", "empty", nil)
	}

	var result map[string]any
	err := withSQLiteTx(func(tx *sql.Tx) error {
		if _, err := ensureThreadTx(tx, threadID); err != nil {
			return err
		}
		current, err := getThreadTodoVersionTx(tx, threadID)
		if err != nil {
			return err
		}
		if baseVersion != nil && *baseVersion != current {
			return newVersionConflict(current, baseVersion)
		}
		var activeCount int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM todo_items WHERE thread_id=? AND deleted_at IS NULL",
			threadID).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount+len(normalized) > TodoMaxItems {
			return newWorkStateError(
				fmt.Sprintf("线程 todo 条目数超过上限 %d", TodoMaxItems),
				"too_many", map[string]any{"limit": TodoMaxItems})
		}
		newVersion := current + 1
		var maxNum, maxPos int
		_ = tx.QueryRow("SELECT COALESCE(MAX(number), 0) FROM todo_items WHERE thread_id=?", threadID).Scan(&maxNum)
		_ = tx.QueryRow("SELECT COALESCE(MAX(position), 0) FROM todo_items WHERE thread_id=?", threadID).Scan(&maxPos)
		changes := make([]map[string]any, 0, len(normalized))
		for idx, text := range normalized {
			number := maxNum + idx + 1
			position := maxPos + idx + 1
			itemUID := uid()
			if _, err := tx.Exec(
				"INSERT INTO todo_items (uid, thread_id, number, content, status, position, rev, synced) "+
					"VALUES (?,?,?,?,?,?,?,0)",
				itemUID, threadID, number, text, "pending", position, newVersion); err != nil {
				return err
			}
			changes = append(changes, map[string]any{
				"id": fmt.Sprintf("#%d", number), "number": number, "uid": itemUID,
				"content": text, "status": "pending",
			})
		}
		if _, err := tx.Exec(
			"UPDATE work_threads SET todo_version=?, rev=?, updated_at=CURRENT_TIMESTAMP, "+
				"synced=0 WHERE thread_id=?", newVersion, newVersion, threadID); err != nil {
			return err
		}
		counts, err := todoCountsTx(tx, threadID)
		if err != nil {
			return err
		}
		result = map[string]any{
			"kind": "todo", "thread_id": threadID, "version": newVersion,
			"changes": changes, "counts": counts,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	go SyncPending(nil)
	return result, nil
}

// UpdateTodoItems 批量更新 todo 内容/状态：检查线程版本，全部成功才递增版本。
func UpdateTodoItems(threadID string, updatesArg any, baseVersion *int, requireBase bool) (map[string]any, error) {
	var updates []map[string]any
	switch v := updatesArg.(type) {
	case []map[string]any:
		updates = v
	case []any:
		for _, raw := range v {
			if m, ok := raw.(map[string]any); ok {
				updates = append(updates, m)
			} else {
				updates = append(updates, nil)
			}
		}
	case map[string]any:
		updates = []map[string]any{v}
	}
	if len(updates) == 0 {
		return nil, newWorkStateError("items 不能为空", "empty", nil)
	}
	if requireBase && baseVersion == nil {
		return nil, newWorkStateError("缺少 base_version，无法校验并发修改", "missing_base_version", nil)
	}
	var result map[string]any
	changedAny := false
	err := withSQLiteTx(func(tx *sql.Tx) error {
		if _, err := ensureThreadTx(tx, threadID); err != nil {
			return err
		}
		current, err := getThreadTodoVersionTx(tx, threadID)
		if err != nil {
			return err
		}
		if baseVersion != nil && *baseVersion != current {
			return newVersionConflict(current, baseVersion)
		}
		type resolvedItem struct {
			row     todoRow
			content string
			status  string
		}
		var resolved []resolvedItem
		for _, u := range updates {
			if u == nil {
				return newWorkStateError("items 每一项必须是对象", "bad_request", nil)
			}
			var ident any
			if v, ok := u["id"]; ok {
				ident = v
			} else if v, ok := u["number"]; ok {
				ident = v
			} else if v, ok := u["uid"]; ok {
				ident = v
			}
			row, err := todoLookupTx(tx, threadID, ident)
			if err != nil {
				return err
			}
			if row == nil {
				return newWorkStateError(
					fmt.Sprintf("todo 不存在：%s", pyStr(ident)), "not_found",
					map[string]any{"id": ident})
			}
			contentVal, contentPresent := u["content"]
			statusVal, statusPresent := u["status"]
			hasContent := contentPresent && contentVal != nil
			hasStatus := statusPresent && statusVal != nil
			if !hasContent && !hasStatus {
				return newWorkStateError("需要提供 content 或 status 才能更新", "bad_request", nil)
			}
			content := row.Content
			status := row.Status
			if hasContent {
				content = strings.TrimSpace(pyStr(contentVal))
				if content == "" {
					return newWorkStateError("待办内容不能为空", "empty", nil)
				}
				if utf8.RuneCountInString(content) > TodoMaxContentChars {
					return newWorkStateError(
						fmt.Sprintf("单条待办内容超过上限 %d 字符", TodoMaxContentChars),
						"too_long", map[string]any{"limit": TodoMaxContentChars})
				}
			}
			if hasStatus {
				status = strings.TrimSpace(pyStr(statusVal))
				valid := false
				for _, s := range TodoStatuses {
					if status == s {
						valid = true
						break
					}
				}
				if !valid {
					return newWorkStateError(
						fmt.Sprintf("非法状态：%s（可选 %s）", status, strings.Join(TodoStatuses, "/")),
						"invalid_status", map[string]any{"status": status})
				}
			}
			resolved = append(resolved, resolvedItem{row: *row, content: content, status: status})
		}
		var changed []resolvedItem
		for _, it := range resolved {
			if it.content == it.row.Content && it.status == it.row.Status {
				continue
			}
			changed = append(changed, it)
		}
		newVersion := current
		changes := make([]map[string]any, 0)
		if len(changed) > 0 {
			changedAny = true
			newVersion = current + 1
			for _, it := range changed {
				completedExpr := ""
				if it.status == "done" && it.row.Status != "done" {
					completedExpr = "CURRENT_TIMESTAMP"
				} else if it.status != "done" {
					completedExpr = "NULL"
				}
				if completedExpr == "" {
					if _, err := tx.Exec(
						"UPDATE todo_items SET content=?, status=?, updated_at=CURRENT_TIMESTAMP, "+
							"rev=?, synced=0 WHERE uid=?",
						it.content, it.status, newVersion, it.row.UID); err != nil {
						return err
					}
				} else {
					if _, err := tx.Exec(
						"UPDATE todo_items SET content=?, status=?, updated_at=CURRENT_TIMESTAMP, "+
							"completed_at="+completedExpr+", rev=?, synced=0 WHERE uid=?",
						it.content, it.status, newVersion, it.row.UID); err != nil {
						return err
					}
				}
				changes = append(changes, map[string]any{
					"id": fmt.Sprintf("#%d", it.row.Number), "number": it.row.Number,
					"uid": it.row.UID, "content": it.content, "status": it.status,
				})
			}
			if _, err := tx.Exec(
				"UPDATE work_threads SET todo_version=?, rev=?, updated_at=CURRENT_TIMESTAMP, "+
					"synced=0 WHERE thread_id=?", newVersion, newVersion, threadID); err != nil {
				return err
			}
		}
		counts, err := todoCountsTx(tx, threadID)
		if err != nil {
			return err
		}
		result = map[string]any{
			"kind": "todo", "thread_id": threadID, "version": newVersion,
			"changes": changes, "counts": counts,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if changedAny {
		go SyncPending(nil)
	}
	return result, nil
}

// DeleteTodoItem 用户删除 todo：写删除墓碑（不物理删行），递增线程版本。
func DeleteTodoItem(threadID string, identifier any, baseVersion *int) (map[string]any, error) {
	var result map[string]any
	err := withSQLiteTx(func(tx *sql.Tx) error {
		if _, err := ensureThreadTx(tx, threadID); err != nil {
			return err
		}
		current, err := getThreadTodoVersionTx(tx, threadID)
		if err != nil {
			return err
		}
		if baseVersion != nil && *baseVersion != current {
			return newVersionConflict(current, baseVersion)
		}
		row, err := todoLookupTx(tx, threadID, identifier)
		if err != nil {
			return err
		}
		if row == nil {
			return newWorkStateError(
				fmt.Sprintf("todo 不存在：%s", pyStr(identifier)), "not_found",
				map[string]any{"id": identifier})
		}
		newVersion := current + 1
		if _, err := tx.Exec(
			"UPDATE todo_items SET deleted_at=CURRENT_TIMESTAMP, updated_at=CURRENT_TIMESTAMP, "+
				"rev=?, synced=0 WHERE uid=?", newVersion, row.UID); err != nil {
			return err
		}
		if _, err := tx.Exec(
			"UPDATE work_threads SET todo_version=?, rev=?, updated_at=CURRENT_TIMESTAMP, "+
				"synced=0 WHERE thread_id=?", newVersion, newVersion, threadID); err != nil {
			return err
		}
		counts, err := todoCountsTx(tx, threadID)
		if err != nil {
			return err
		}
		result = map[string]any{
			"kind": "todo", "thread_id": threadID, "version": newVersion,
			"deleted": map[string]any{
				"id": fmt.Sprintf("#%d", row.Number), "number": row.Number, "uid": row.UID,
			},
			"changes": []map[string]any{{
				"id": fmt.Sprintf("#%d", row.Number), "number": row.Number,
				"uid": row.UID, "deleted": true,
			}},
			"counts": counts,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	go SyncPending(nil)
	return result, nil
}

// ===== 摘要版本 =====

// Summary 不可变摘要版本。
type Summary struct {
	UID       string
	ThreadID  string
	Version   int
	Content   string
	Length    int
	Source    string
	SessionID string
	CreatedAt any
}

// HandoffRecord 交接记录。
type HandoffRecord struct {
	UID       string
	ThreadID  string
	SessionID string
	Reason    string
	CreatedAt any
}

// SavedSummaryHandoff 一次保存得到的摘要版本与交接记录。
type SavedSummaryHandoff struct {
	Summary *Summary
	Handoff *HandoffRecord
}

func summaryFromRow(tx *sql.Tx, uid, threadID, content, source, sessionID string, version int) (*Summary, error) {
	var created sql.NullString
	if err := tx.QueryRow("SELECT created_at FROM summary_versions WHERE uid=?", uid).Scan(&created); err != nil {
		return nil, err
	}
	return &Summary{
		UID: uid, ThreadID: threadID, Version: version, Content: content,
		Length: utf8.RuneCountInString(content), Source: source, SessionID: sessionID,
		CreatedAt: tsOrNil(created),
	}, nil
}

func scanSummaryRow(row *sql.Row) (*Summary, error) {
	var s Summary
	var created sql.NullString
	err := row.Scan(&s.UID, &s.ThreadID, &s.Version, &s.Content, &s.Source, &s.SessionID, &created)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.Length = utf8.RuneCountInString(s.Content)
	s.CreatedAt = tsOrNil(created)
	return &s, nil
}

// GetCurrentSummaryVersion 当前最大摘要版本号。
func GetCurrentSummaryVersion(threadID string) int {
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return 0
	}
	var v int
	_ = sqliteDB.QueryRow(
		"SELECT COALESCE(MAX(version), 0) FROM summary_versions WHERE thread_id=?",
		threadID).Scan(&v)
	return v
}

// GetCurrentSummary 最新摘要版本。
func GetCurrentSummary(threadID string) (*Summary, bool) {
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return nil, false
	}
	row := sqliteDB.QueryRow(
		"SELECT uid, thread_id, version, content, source, session_id, created_at "+
			"FROM summary_versions WHERE thread_id=? ORDER BY version DESC LIMIT 1", threadID)
	s, err := scanSummaryRow(row)
	if err != nil || s == nil {
		return nil, false
	}
	return s, true
}

// GetSummaryVersion 按版本取摘要。
func GetSummaryVersion(threadID string, version any) (*Summary, bool) {
	v := 0
	switch x := version.(type) {
	case int:
		v = x
	case int64:
		v = int(x)
	case float64:
		v = int(x)
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return nil, false
		}
		v = n
	default:
		return nil, false
	}
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return nil, false
	}
	row := sqliteDB.QueryRow(
		"SELECT uid, thread_id, version, content, source, session_id, created_at "+
			"FROM summary_versions WHERE thread_id=? AND version=?", threadID, v)
	s, err := scanSummaryRow(row)
	if err != nil || s == nil {
		return nil, false
	}
	return s, true
}

// ListSummaryVersions 按版本降序列出摘要元数据。
func ListSummaryVersions(threadID string) []map[string]any {
	mu.Lock()
	defer mu.Unlock()
	out := make([]map[string]any, 0)
	if sqliteDB == nil {
		return out
	}
	rows, err := sqliteDB.Query(
		"SELECT uid, thread_id, version, source, session_id, created_at, LENGTH(content) "+
			"FROM summary_versions WHERE thread_id=? ORDER BY version DESC", threadID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var uid, tid, source, sessionID string
		var version, length int
		var created sql.NullString
		if err := rows.Scan(&uid, &tid, &version, &source, &sessionID, &created, &length); err != nil {
			continue
		}
		out = append(out, map[string]any{
			"uid": uid, "thread_id": tid, "version": version, "source": source,
			"session_id": sessionID, "created_at": tsOrNil(created), "length": length,
		})
	}
	return out
}

func validateSummaryContent(content string) (string, error) {
	text := strings.TrimSpace(content)
	if text == "" {
		return "", newWorkStateError("摘要内容不能为空", "empty", nil)
	}
	if n := utf8.RuneCountInString(text); n > SummaryMaxChars {
		return "", newWorkStateError(
			fmt.Sprintf("摘要超过单份上限 %d 字符（当前 %d），已拒绝保存；请精简内容或分次提交",
				SummaryMaxChars, n),
			"too_long", map[string]any{"limit": SummaryMaxChars, "length": n})
	}
	return text, nil
}

func insertSummaryVersionTx(tx *sql.Tx, threadID, content, source, sessionID string) (string, int, error) {
	var current int
	if err := tx.QueryRow(
		"SELECT COALESCE(MAX(version), 0) FROM summary_versions WHERE thread_id=?",
		threadID).Scan(&current); err != nil {
		return "", 0, err
	}
	version := current + 1
	uidVal := uid()
	if _, err := tx.Exec(
		"INSERT INTO summary_versions (uid, thread_id, version, content, source, session_id, synced) "+
			"VALUES (?,?,?,?,?,?,0)",
		uidVal, threadID, version, content, source, sessionID); err != nil {
		return "", 0, err
	}
	return uidVal, version, nil
}

// SaveSummary 保存不可变摘要新版本；expectedVersion 不符时返回 VersionConflict。
func SaveSummary(threadID, content, source, sessionID string, expectedVersion *int) (*Summary, error) {
	text, verr := validateSummaryContent(content)
	if verr != nil {
		return nil, verr
	}
	if source == "" {
		source = SourceUserEdit
	}
	var saved *Summary
	err := withSQLiteTx(func(tx *sql.Tx) error {
		if _, err := ensureThreadTx(tx, threadID); err != nil {
			return err
		}
		var current int
		if err := tx.QueryRow(
			"SELECT COALESCE(MAX(version), 0) FROM summary_versions WHERE thread_id=?",
			threadID).Scan(&current); err != nil {
			return err
		}
		if expectedVersion != nil && *expectedVersion != current {
			return newVersionConflict(current, expectedVersion)
		}
		version := current + 1
		uidVal := uid()
		if _, err := tx.Exec(
			"INSERT INTO summary_versions (uid, thread_id, version, content, source, session_id, synced) "+
				"VALUES (?,?,?,?,?,?,0)",
			uidVal, threadID, version, text, source, sessionID); err != nil {
			return err
		}
		var err error
		saved, err = summaryFromRow(tx, uidVal, threadID, text, source, sessionID, version)
		return err
	})
	if err != nil {
		return nil, err
	}
	pruneSummaryVersions(threadID, nil)
	go SyncPending(nil)
	return saved, nil
}

// SaveSummaryAndHandoff 压缩工具：同事务写不可变摘要版本 + 待接走交接记录。
func SaveSummaryAndHandoff(threadID, content, source, sessionID, reason string) (*SavedSummaryHandoff, error) {
	text, verr := validateSummaryContent(content)
	if verr != nil {
		return nil, verr
	}
	if source == "" {
		source = SourceModelCompress
	}
	if reason == "" {
		reason = "compress"
	}
	handoffUID := uid()
	var saved *SavedSummaryHandoff
	err := withSQLiteTx(func(tx *sql.Tx) error {
		if _, err := ensureThreadTx(tx, threadID); err != nil {
			return err
		}
		var current int
		if err := tx.QueryRow(
			"SELECT COALESCE(MAX(version), 0) FROM summary_versions WHERE thread_id=?",
			threadID).Scan(&current); err != nil {
			return err
		}
		version := current + 1
		uidVal := uid()
		if _, err := tx.Exec(
			"INSERT INTO summary_versions (uid, thread_id, version, content, source, session_id, synced) "+
				"VALUES (?,?,?,?,?,?,0)",
			uidVal, threadID, version, text, source, sessionID); err != nil {
			return err
		}
		if _, err := tx.Exec(
			"UPDATE thread_handoffs SET applied=1, applied_session='', applied_at=CURRENT_TIMESTAMP, "+
				"rev=rev+1, updated_at=CURRENT_TIMESTAMP, synced=0 WHERE thread_id=? AND applied=0",
			threadID); err != nil {
			return err
		}
		if _, err := tx.Exec(
			"INSERT INTO thread_handoffs (uid, thread_id, session_id, applied, applied_session, reason, rev, synced) "+
				"VALUES (?,?,?,0,'',?,1,0)",
			handoffUID, threadID, sessionID, reason); err != nil {
			return err
		}
		sum, err := summaryFromRow(tx, uidVal, threadID, text, source, sessionID, version)
		if err != nil {
			return err
		}
		saved = &SavedSummaryHandoff{
			Summary: sum,
			Handoff: &HandoffRecord{
				UID: handoffUID, ThreadID: threadID, SessionID: sessionID,
				Reason: reason, CreatedAt: sum.CreatedAt,
			},
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	pruneSummaryVersions(threadID, nil)
	go SyncPending(nil)
	return saved, nil
}

// PruneSummaryVersions 公开的摘要版本清理入口。
func PruneSummaryVersions(threadID string, keep *int) {
	pruneSummaryVersions(threadID, keep)
}

func pruneSummaryVersions(threadID string, keep *int) {
	keepN := SummaryKeepVersions
	if keep != nil {
		keepN = *keep
	}
	if keepN < 1 {
		keepN = 1
	}
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return
	}
	rows, err := sqliteDB.Query(
		"SELECT version FROM summary_versions WHERE thread_id=? ORDER BY version DESC", threadID)
	if err != nil {
		return
	}
	var versions []int
	for rows.Next() {
		var v int
		if rows.Scan(&v) == nil {
			versions = append(versions, v)
		}
	}
	rows.Close()
	if len(versions) <= keepN {
		return
	}
	pinned := map[int]bool{}
	prows, err := sqliteDB.Query(
		"SELECT sw.pinned_summary_version FROM session_work sw "+
			"WHERE sw.thread_id=? AND sw.pinned_summary_version IS NOT NULL", threadID)
	if err == nil {
		for prows.Next() {
			var v int
			if prows.Scan(&v) == nil {
				pinned[v] = true
			}
		}
		prows.Close()
	}
	keepVersions := map[int]bool{}
	for i := 0; i < keepN && i < len(versions); i++ {
		keepVersions[versions[i]] = true
	}
	for v := range pinned {
		keepVersions[v] = true
	}
	for _, v := range versions {
		if !keepVersions[v] {
			_, _ = sqliteDB.Exec(
				"DELETE FROM summary_versions WHERE thread_id=? AND version=?", threadID, v)
		}
	}
}

// ===== 交接记录 =====

// Handoff 待生效的交接记录 + 对应最新摘要版本。
type Handoff struct {
	UID            string
	ThreadID       string
	SessionID      string
	Applied        bool
	AppliedSession string
	AppliedAt      any
	Reason         string
	Rev            int
	CreatedAt      any
	UpdatedAt      any
	SummaryVersion int
	Content        string
	Length         int
}

// PendingHandoff 取最近一条未接走的交接记录；不固定版本，按需返回当时最新摘要。
func PendingHandoff() (Handoff, bool) {
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return Handoff{}, false
	}
	_ = migrateLegacyHandoffs(sqliteDB)
	var h Handoff
	var applied int
	var appliedSession, reason string
	var appliedAt, createdAt, updatedAt sql.NullString
	err := sqliteDB.QueryRow(
		"SELECT uid, thread_id, session_id, applied, applied_session, applied_at, reason, "+
			"rev, created_at, updated_at FROM thread_handoffs WHERE applied=0 ORDER BY rowid DESC LIMIT 1").
		Scan(&h.UID, &h.ThreadID, &h.SessionID, &applied, &appliedSession, &appliedAt,
			&reason, &h.Rev, &createdAt, &updatedAt)
	if err != nil {
		return Handoff{}, false
	}
	h.Applied = applied != 0
	h.AppliedSession = appliedSession
	h.Reason = reason
	h.AppliedAt = tsOrNil(appliedAt)
	h.CreatedAt = tsOrNil(createdAt)
	h.UpdatedAt = tsOrNil(updatedAt)

	var version int
	_ = sqliteDB.QueryRow(
		"SELECT COALESCE(MAX(version), 0) FROM summary_versions WHERE thread_id=?", h.ThreadID).
		Scan(&version)
	h.SummaryVersion = version
	if version > 0 {
		var content sql.NullString
		if err := sqliteDB.QueryRow(
			"SELECT content FROM summary_versions WHERE thread_id=? AND version=?",
			h.ThreadID, version).Scan(&content); err == nil {
			h.Content = content.String
			h.Length = utf8.RuneCountInString(h.Content)
		}
	}
	return h, true
}

// ClaimHandoff 接走交接记录：创建/选定会话，继承线程，固定当时的摘要版本并标记已接走。
func ClaimHandoff(handoffUID, sessionID string) map[string]any {
	var result map[string]any
	_ = withSQLiteTx(func(tx *sql.Tx) error {
		var uidVal, threadID, rowSession, appliedSession, reason string
		var applied, rev int
		var appliedAt, createdAt, updatedAt sql.NullString
		err := tx.QueryRow(
			"SELECT uid, thread_id, session_id, applied, applied_session, applied_at, reason, "+
				"rev, created_at, updated_at FROM thread_handoffs WHERE uid=?", handoffUID).
			Scan(&uidVal, &threadID, &rowSession, &applied, &appliedSession, &appliedAt,
				&reason, &rev, &createdAt, &updatedAt)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if applied != 0 {
			var latest int
			_ = tx.QueryRow(
				"SELECT COALESCE(MAX(version),0) FROM summary_versions WHERE thread_id=?",
				threadID).Scan(&latest)
			result = map[string]any{
				"uid": uidVal, "thread_id": threadID, "session_id": rowSession,
				"applied_session": appliedSession, "summary_version": latest,
				"already_applied": true,
			}
			return nil
		}
		if _, err := ensureThreadTx(tx, threadID); err != nil {
			return err
		}
		if _, err := tx.Exec(
			"INSERT INTO chat_sessions (id, synced) VALUES (?, 0) "+
				"ON CONFLICT(id) DO UPDATE SET status='active', updated_at=CURRENT_TIMESTAMP, synced=0",
			sessionID); err != nil {
			return err
		}
		var version int
		_ = tx.QueryRow(
			"SELECT COALESCE(MAX(version),0) FROM summary_versions WHERE thread_id=?",
			threadID).Scan(&version)
		var pinned any
		if version > 0 {
			pinned = version
		}
		var existing string
		err = tx.QueryRow("SELECT session_id FROM session_work WHERE session_id=?", sessionID).Scan(&existing)
		if err == nil {
			if _, err := tx.Exec(
				"UPDATE session_work SET thread_id=?, pinned_summary_version=?, "+
					"pinned_at=CASE WHEN ? IS NULL THEN NULL ELSE CURRENT_TIMESTAMP END, "+
					"rev=rev+1, synced=0 WHERE session_id=?",
				threadID, pinned, pinned, sessionID); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(
				"INSERT INTO session_work (session_id, thread_id, pinned_summary_version, "+
					"pinned_at, rev, synced) VALUES (?,?,?,CASE WHEN ? IS NULL THEN NULL "+
					"ELSE CURRENT_TIMESTAMP END,1,0)",
				sessionID, threadID, pinned, pinned); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(
			"UPDATE thread_handoffs SET applied=1, applied_session=?, applied_at=CURRENT_TIMESTAMP, "+
				"rev=rev+1, updated_at=CURRENT_TIMESTAMP, synced=0 WHERE uid=?",
			sessionID, handoffUID); err != nil {
			return err
		}
		result = map[string]any{
			"uid": handoffUID, "thread_id": threadID, "session_id": sessionID,
			"summary_version": version, "pinned_summary_version": pinned,
			"already_applied": false,
		}
		return nil
	})
	go SyncPending(nil)
	return result
}

// ApplyHandoff 兼容旧接口：标记交接记录已在 sessionID 生效。
func ApplyHandoff(handoffUID, sessionID string) {
	if handoffUID == "" {
		return
	}
	_ = withSQLiteTx(func(tx *sql.Tx) error {
		var one string
		err := tx.QueryRow("SELECT uid FROM thread_handoffs WHERE uid=?", handoffUID).Scan(&one)
		if err == nil {
			_, err = tx.Exec(
				"UPDATE thread_handoffs SET applied=1, applied_session=?, "+
					"applied_at=CURRENT_TIMESTAMP, rev=rev+1, updated_at=CURRENT_TIMESTAMP, "+
					"synced=0 WHERE uid=?", sessionID, handoffUID)
			return err
		}
		_, err = tx.Exec(
			"INSERT INTO handoff_applied (uid, applied_session) VALUES (?, ?) "+
				"ON CONFLICT(uid) DO UPDATE SET applied_session=excluded.applied_session, "+
				"applied_at=CURRENT_TIMESTAMP", handoffUID, sessionID)
		return err
	})
	go SyncPending(nil)
}

// GetMessageContent 按 uid 取单条消息内容（供旧交接文档回读）。
func GetMessageContent(uidVal string) (string, bool) {
	if uidVal == "" {
		return "", false
	}
	mu.Lock()
	defer mu.Unlock()
	if sqliteDB == nil {
		return "", false
	}
	var content sql.NullString
	err := sqliteDB.QueryRow("SELECT content FROM chat_messages WHERE uid=?", uidVal).Scan(&content)
	if err != nil {
		return "", false
	}
	return content.String, true
}

// ===== 旧库迁移 =====

func stripHistoryTags(content string) string {
	text := strings.TrimSpace(content)
	if strings.HasPrefix(text, HandoffOpen) {
		text = strings.TrimSpace(text[len(HandoffOpen):])
	}
	if strings.HasSuffix(text, HandoffClose) {
		text = strings.TrimRight(text[:len(text)-len(HandoffClose)], " \t\r\n")
	}
	return text
}

func migrateLegacyHandoffs(conn *sql.DB) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(
		"SELECT id, uid, session_id, content FROM chat_messages "+
			"WHERE role=? AND substr(content, 1, ?) = ? ORDER BY id",
		InsertUserRole, len(HandoffOpen), HandoffOpen)
	if err != nil {
		return err
	}
	type legacyRow struct {
		ID        int
		UID       sql.NullString
		SessionID string
		Content   sql.NullString
	}
	var legacyRows []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.ID, &r.UID, &r.SessionID, &r.Content); err != nil {
			rows.Close()
			return err
		}
		legacyRows = append(legacyRows, r)
	}
	rows.Close()
	if len(legacyRows) == 0 {
		return nil
	}
	appliedMap := map[string]string{}
	arows, err := tx.Query("SELECT uid, applied_session FROM handoff_applied")
	if err == nil {
		for arows.Next() {
			var uid string
			var session sql.NullString
			if arows.Scan(&uid, &session) == nil {
				appliedMap[uid] = session.String
			}
		}
		arows.Close()
	}

	pendingByThread := map[string]string{}
	importedAny := false
	for _, row := range legacyRows {
		oldUID := ""
		if row.UID.Valid {
			oldUID = row.UID.String
		}
		if oldUID != "" {
			if v, ok := metaGetTx(tx, "legacy_msg_imported:"+oldUID); ok && v == "1" {
				continue
			}
		}
		text := stripHistoryTags(row.Content.String)
		if text == "" {
			continue
		}
		importedAny = true
		sourceSession := row.SessionID
		var threadID string
		err := tx.QueryRow("SELECT thread_id FROM session_work WHERE session_id=?", sourceSession).Scan(&threadID)
		if err == sql.ErrNoRows {
			if threadID, err = ensureThreadTx(tx, ""); err != nil {
				return err
			}
			tid := threadID
			if _, err := ensureSessionWorkTx(tx, sourceSession, tid, nil); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		uidVal, version, err := insertSummaryVersionTx(tx, threadID, text, SourceLegacyImport, sourceSession)
		if err != nil {
			return err
		}
		target, isApplied := "", false
		if oldUID != "" {
			if t, ok := appliedMap[oldUID]; ok {
				target, isApplied = t, true
			}
		}
		if isApplied {
			if target == "" {
				target = sourceSession
			}
			if target != sourceSession {
				if _, err := tx.Exec(
					"INSERT INTO chat_sessions (id, synced) VALUES (?, 0) ON CONFLICT(id) DO NOTHING",
					target); err != nil {
					return err
				}
				tid := threadID
				if _, err := ensureSessionWorkTx(tx, target, tid, &version); err != nil {
					return err
				}
				if _, err := tx.Exec(
					"UPDATE session_work SET pinned_summary_version=?, pinned_at=CURRENT_TIMESTAMP, "+
						"rev=rev+1, synced=0 WHERE session_id=?", version, target); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(
					"UPDATE session_work SET pinned_summary_version=?, pinned_at=CURRENT_TIMESTAMP, "+
						"rev=rev+1, synced=0 WHERE session_id=?", version, sourceSession); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(
				"INSERT OR IGNORE INTO thread_handoffs "+
					"(uid, thread_id, session_id, applied, applied_session, applied_at, reason, rev, synced) "+
					"VALUES (?,?,?,1,?,CURRENT_TIMESTAMP,?,1,0)",
				uidVal, threadID, sourceSession, target, "legacy_import"); err != nil {
				return err
			}
		} else {
			pendingByThread[threadID] = sourceSession
		}
		if oldUID != "" {
			if err := metaSetTx(tx, "legacy_msg_imported:"+oldUID, "1"); err != nil {
				return err
			}
		}
	}
	for threadID, sourceSession := range pendingByThread {
		var one int
		err := tx.QueryRow(
			"SELECT 1 FROM thread_handoffs WHERE thread_id=? AND applied=0 LIMIT 1",
			threadID).Scan(&one)
		if err == nil {
			continue
		}
		if _, err := tx.Exec(
			"INSERT INTO thread_handoffs "+
				"(uid, thread_id, session_id, applied, applied_session, reason, rev, synced) "+
				"VALUES (?,?,?,0,'',?,1,0)",
			uid(), threadID, sourceSession, "legacy_import"); err != nil {
			return err
		}
	}
	if importedAny {
		if err := metaSetTx(tx, "legacy_work_state_migrated", "1"); err != nil {
			return err
		}
	}
	return tx.Commit()
}
