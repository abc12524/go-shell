// Package db：存储层（对应 core/db.py）
//
// 单一读写源 + 在线副本：
//  1. 本地 SQLite 是唯一读写源；
//  2. 在线 MySQL 仅作同步副本，按 uid 幂等去重；
//  3. 每条记录带 synced 标记，失败保持未同步下次重试。
package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"

	"go-shell/internal/config"
	"go-shell/internal/events"
)

// InsertUserRole 合成注入的用户消息角色（skill 名单 / OV 块）
const InsertUserRole = "insert_user"

var (
	mu          sync.Mutex
	sqliteDB    *sql.DB
	mysqlDB     *sql.DB
	syncEnabled bool
	ready       bool
)

func uid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func chatRole(role string) string {
	if role == InsertUserRole {
		return "user"
	}
	return role
}

func openSQLite() (*sql.DB, error) {
	if sqliteDB != nil {
		return sqliteDB, nil
	}
	dsn := "file:" + config.SQLitePath + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)"
	// data/ 目录不存在时自动创建（全新部署只带二进制 + .env 即可启动）
	_ = os.MkdirAll(filepath.Dir(config.SQLitePath), 0o755)
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1) // 串行化写入，避免 SQLITE_BUSY
	sqliteDB = conn
	return conn, nil
}

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS chat_sessions (
    id         TEXT PRIMARY KEY,
    status     TEXT NOT NULL DEFAULT 'active',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    synced     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS chat_messages (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    uid               TEXT NULL,
    session_id        TEXT NOT NULL,
    role              TEXT NOT NULL,
    content           TEXT NULL,
    tool_calls_json   TEXT NULL,
    tool_call_id      TEXT NULL,
    reasoning_content TEXT NULL,
    output_items_json TEXT NULL,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    synced            INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sync_meta (
    key   TEXT PRIMARY KEY,
    value TEXT
);
CREATE TABLE IF NOT EXISTS handoff_applied (
    uid             TEXT PRIMARY KEY,
    applied_session TEXT NOT NULL DEFAULT '',
    applied_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS work_threads (
    thread_id   TEXT PRIMARY KEY,
    todo_version INTEGER NOT NULL DEFAULT 0,
    rev         INTEGER NOT NULL DEFAULT 0,
    created_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    synced      INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS session_work (
    session_id             TEXT PRIMARY KEY,
    thread_id              TEXT NOT NULL,
    pinned_summary_version INTEGER NULL,
    pinned_at              TIMESTAMP NULL,
    rev                    INTEGER NOT NULL DEFAULT 1,
    synced                 INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS todo_items (
    uid          TEXT PRIMARY KEY,
    thread_id    TEXT NOT NULL,
    number       INTEGER NOT NULL,
    content      TEXT NOT NULL,
    status       TEXT NOT NULL DEFAULT 'pending',
    position     INTEGER NOT NULL DEFAULT 0,
    created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    completed_at TIMESTAMP NULL,
    deleted_at   TIMESTAMP NULL,
    rev          INTEGER NOT NULL DEFAULT 1,
    synced       INTEGER NOT NULL DEFAULT 0,
    UNIQUE (thread_id, number)
);
CREATE INDEX IF NOT EXISTS idx_todo_thread ON todo_items (thread_id, deleted_at, number);
CREATE TABLE IF NOT EXISTS summary_versions (
    uid        TEXT PRIMARY KEY,
    thread_id  TEXT NOT NULL,
    version    INTEGER NOT NULL,
    content    TEXT NOT NULL,
    source     TEXT NOT NULL,
    session_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    synced     INTEGER NOT NULL DEFAULT 0,
    UNIQUE (thread_id, version)
);
CREATE INDEX IF NOT EXISTS idx_summary_thread ON summary_versions (thread_id, version);
CREATE TABLE IF NOT EXISTS thread_handoffs (
    uid             TEXT PRIMARY KEY,
    thread_id       TEXT NOT NULL,
    session_id      TEXT NOT NULL DEFAULT '',
    applied         INTEGER NOT NULL DEFAULT 0,
    applied_session TEXT NOT NULL DEFAULT '',
    applied_at      TIMESTAMP NULL,
    reason          TEXT NOT NULL DEFAULT '',
    rev             INTEGER NOT NULL DEFAULT 1,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    synced          INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_handoff_pending ON thread_handoffs (applied, rev);
`

func tableColumns(conn *sql.DB, table string) (map[string]bool, error) {
	rows, err := conn.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func migrateLegacyColumns(conn *sql.DB) error {
	msgCols, err := tableColumns(conn, "chat_messages")
	if err != nil {
		return err
	}
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"reasoning_content", "ALTER TABLE chat_messages ADD COLUMN reasoning_content TEXT"},
		{"output_items_json", "ALTER TABLE chat_messages ADD COLUMN output_items_json TEXT"},
		{"uid", "ALTER TABLE chat_messages ADD COLUMN uid TEXT"},
		{"synced", "ALTER TABLE chat_messages ADD COLUMN synced INTEGER NOT NULL DEFAULT 0"},
	} {
		if msgCols[col.name] {
			continue
		}
		if _, err := conn.Exec(col.ddl); err != nil {
			return err
		}
	}
	sessCols, err := tableColumns(conn, "chat_sessions")
	if err != nil {
		return err
	}
	if !sessCols["synced"] {
		if _, err := conn.Exec("ALTER TABLE chat_sessions ADD COLUMN synced INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	return nil
}

// ResolveBackend 初始化 SQLite，并在配置允许时开启 MySQL 同步
func ResolveBackend(sink events.Sink) error {
	mu.Lock()
	defer mu.Unlock()
	if ready {
		return nil
	}
	conn, err := openSQLite()
	if err != nil {
		return err
	}
	if _, err := conn.Exec(sqliteSchema); err != nil {
		return fmt.Errorf("SQLite 建表失败: %w", err)
	}
	if err := migrateLegacyColumns(conn); err != nil {
		return fmt.Errorf("SQLite 迁移旧表结构失败: %w", err)
	}
	// 旧数据补 uid + 唯一索引
	conn.Exec("UPDATE chat_messages SET uid = 'legacy-' || id WHERE uid IS NULL OR uid = ''")
	conn.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_msg_uid ON chat_messages (uid)")
	conn.Exec("CREATE INDEX IF NOT EXISTS idx_session_id ON chat_messages (session_id, id)")
	if err := migrateLegacyHandoffs(conn); err != nil {
		return fmt.Errorf("SQLite 迁移旧交接失败: %w", err)
	}
	ready = true

	if config.DBOnline && config.MySQLConfigured() {
		dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=false&loc=UTC",
			config.MySQLUser, config.MySQLPass, config.MySQLHost, config.MySQLPort, config.MySQLDB)
		mconn, err := sql.Open("mysql", dsn)
		if err == nil {
			if err = mconn.Ping(); err == nil {
				if err = initSchemaMySQL(mconn); err == nil {
					mysqlDB = mconn
					syncEnabled = true
				}
			}
		}
		if err != nil {
			events.Warning(sink, "在线 MySQL 不可用，仅使用本地 SQLite："+err.Error(), "mysql_unavailable")
			syncEnabled = false
			if mconn != nil {
				mconn.Close()
			}
		}
	}
	if syncEnabled {
		baselineOnlineSync()
		go SyncPending(sink)
	} else {
		markOnlineDisabled()
	}
	return nil
}

func initSchemaMySQL(conn *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS chat_sessions (
			id         VARCHAR(64) NOT NULL PRIMARY KEY,
			status     ENUM('active','closed') NOT NULL DEFAULT 'active',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS chat_messages (
			id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			uid            VARCHAR(64) NULL,
			session_id     VARCHAR(64) NOT NULL,
			role           VARCHAR(20) NOT NULL,
			content        MEDIUMTEXT NULL,
			tool_calls_json TEXT NULL,
			tool_call_id   VARCHAR(64) NULL,
			reasoning_content MEDIUMTEXT NULL,
			output_items_json TEXT NULL,
			created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			KEY idx_session_id (session_id, id),
			UNIQUE KEY uidx_msg_uid (uid)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS work_threads (
			thread_id    VARCHAR(64) NOT NULL PRIMARY KEY,
			todo_version INT NOT NULL DEFAULT 0,
			rev          INT NOT NULL DEFAULT 0,
			created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS session_work (
			session_id             VARCHAR(64) NOT NULL PRIMARY KEY,
			thread_id              VARCHAR(64) NOT NULL,
			pinned_summary_version INT NULL,
			pinned_at              DATETIME NULL,
			rev                    INT NOT NULL DEFAULT 1
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS todo_items (
			uid          VARCHAR(64) NOT NULL PRIMARY KEY,
			thread_id    VARCHAR(64) NOT NULL,
			number       INT NOT NULL,
			content      TEXT NOT NULL,
			status       VARCHAR(20) NOT NULL DEFAULT 'pending',
			position     INT NOT NULL DEFAULT 0,
			created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME NULL,
			deleted_at   DATETIME NULL,
			rev          INT NOT NULL DEFAULT 1,
			UNIQUE KEY uidx_todo_number (thread_id, number),
			KEY idx_todo_thread (thread_id, deleted_at, number)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS summary_versions (
			uid        VARCHAR(64) NOT NULL PRIMARY KEY,
			thread_id  VARCHAR(64) NOT NULL,
			version    INT NOT NULL,
			content    MEDIUMTEXT NOT NULL,
			source     VARCHAR(32) NOT NULL,
			session_id VARCHAR(64) NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE KEY uidx_summary_version (thread_id, version),
			KEY idx_summary_thread (thread_id, version)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`CREATE TABLE IF NOT EXISTS thread_handoffs (
			uid             VARCHAR(64) NOT NULL PRIMARY KEY,
			thread_id       VARCHAR(64) NOT NULL,
			session_id      VARCHAR(64) NOT NULL DEFAULT '',
			applied         TINYINT NOT NULL DEFAULT 0,
			applied_session VARCHAR(64) NOT NULL DEFAULT '',
			applied_at      DATETIME NULL,
			reason          VARCHAR(32) NOT NULL DEFAULT '',
			rev             INT NOT NULL DEFAULT 1,
			created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			KEY idx_handoff_pending (applied, rev)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}
	for _, s := range stmts {
		if _, err := conn.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

func metaGet(conn *sql.DB, key string) (string, bool) {
	var v string
	err := conn.QueryRow("SELECT value FROM sync_meta WHERE key=?", key).Scan(&v)
	return v, err == nil
}

func metaSet(conn *sql.DB, key, value string) {
	conn.Exec("INSERT INTO sync_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
}

// baselineOnlineSync 开启在线同步时取基线：之前的历史不回传
func baselineOnlineSync() {
	epoch, _ := metaGet(sqliteDB, "online_epoch")
	epochTransition := epoch != "1"
	if epochTransition {
		var msgMax, sessMax int
		sqliteDB.QueryRow("SELECT COALESCE(MAX(id), 0) FROM chat_messages").Scan(&msgMax)
		sqliteDB.QueryRow("SELECT COALESCE(MAX(rowid), 0) FROM chat_sessions").Scan(&sessMax)
		sqliteDB.Exec("UPDATE chat_messages SET synced=1 WHERE id<=?", msgMax)
		sqliteDB.Exec("UPDATE chat_sessions SET synced=1 WHERE rowid<=?", sessMax)
		metaSet(sqliteDB, "online_epoch", "1")
		metaSet(sqliteDB, "online_baseline_msg", fmt.Sprint(msgMax))
		metaSet(sqliteDB, "online_baseline_sess", fmt.Sprint(sessMax))
	}
	if workBase, _ := metaGet(sqliteDB, "online_baseline_work_v1"); epochTransition || workBase != "1" {
		for _, table := range []string{
			"work_threads", "session_work", "todo_items", "summary_versions", "thread_handoffs",
		} {
			sqliteDB.Exec("UPDATE " + table + " SET synced=1")
		}
		metaSet(sqliteDB, "online_baseline_work_v1", "1")
	}
}

func markOnlineDisabled() {
	if v, _ := metaGet(sqliteDB, "online_epoch"); v != "0" {
		metaSet(sqliteDB, "online_epoch", "0")
	}
}

// OnlineEnabled 在线 MySQL 同步是否开启
func OnlineEnabled() bool { return syncEnabled }

// ---------- 会话 ----------

func GetActiveSessionID() string {
	mu.Lock()
	defer mu.Unlock()
	var id string
	err := sqliteDB.QueryRow(
		"SELECT id FROM chat_sessions WHERE status='active' ORDER BY updated_at DESC LIMIT 1").Scan(&id)
	if err != nil {
		return ""
	}
	return id
}

func SessionExists(id string) bool {
	mu.Lock()
	defer mu.Unlock()
	var one int
	return sqliteDB.QueryRow("SELECT 1 FROM chat_sessions WHERE id=?", id).Scan(&one) == nil
}

func CreateSession(id string) {
	CreateSessionWithThread(id, "", nil)
}

// CreateSessionWithThread 新建会话并写入线程关联（threadID 为空时创建新线程）。
func CreateSessionWithThread(id, threadID string, pinnedSummaryVersion *int) {
	err := withSQLiteTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			"INSERT INTO chat_sessions (id, synced) VALUES (?, 0) "+
				"ON CONFLICT(id) DO UPDATE SET status='active', updated_at=CURRENT_TIMESTAMP, synced=0", id); err != nil {
			return err
		}
		_, err := ensureSessionWorkTx(tx, id, threadID, pinnedSummaryVersion)
		return err
	})
	_ = err
	go SyncPending(nil)
}

func CloseSession(id string) {
	mu.Lock()
	sqliteDB.Exec("UPDATE chat_sessions SET status='closed', synced=0 WHERE id=?", id)
	mu.Unlock()
	go SyncPending(nil)
}

func CloseAllActiveSessions() {
	mu.Lock()
	sqliteDB.Exec("UPDATE chat_sessions SET status='closed', synced=0 WHERE status='active'")
	mu.Unlock()
	go SyncPending(nil)
}

// ============= 上下文交接（压缩） =============

// HandoffOpen / HandoffClose：交接文档在消息里的包裹标记。
const (
	HandoffOpen  = "<history>"
	HandoffClose = "</history>"
)

// SaveHandoff 旧接口兼容：仅返回 uid 与正文字符数，不写 chat_messages / 摘要版本 /
// 交接记录。正式摘要版本由 SaveSummaryAndHandoff 写入。
func SaveHandoff(sessionID, body string) (string, int, error) {
	text := strings.TrimSpace(body)
	if text == "" {
		return "", 0, fmt.Errorf("交接文档内容为空")
	}
	return uid(), len([]rune(text)), nil
}

func CountUserTurns(sessionID string) int {
	mu.Lock()
	defer mu.Unlock()
	var n int
	sqliteDB.QueryRow(
		"SELECT COUNT(*) FROM chat_messages WHERE session_id=? AND role='user'", sessionID).Scan(&n)
	return n
}

// RecentSession 最近会话列表条目
type RecentSession struct {
	ID        string
	Status    string
	UpdatedAt string
	Count     int
}

func ListRecentSessions(limit int) []RecentSession {
	mu.Lock()
	defer mu.Unlock()
	rows, err := sqliteDB.Query(
		"SELECT s.id, s.status, s.updated_at, "+
			"(SELECT COUNT(*) FROM chat_messages m WHERE m.session_id = s.id) "+
			"FROM chat_sessions s ORDER BY s.updated_at DESC, s.id DESC LIMIT ?", limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []RecentSession
	for rows.Next() {
		var s RecentSession
		if rows.Scan(&s.ID, &s.Status, &s.UpdatedAt, &s.Count) == nil {
			out = append(out, s)
		}
	}
	return out
}

// ---------- 消息 ----------

// AppendMessages 批量追加消息（map 格式：role/content/tool_calls/tool_call_id/...）
func AppendMessages(sessionID string, msgs []map[string]any) {
	if len(msgs) == 0 {
		return
	}
	mu.Lock()
	for _, m := range msgs {
		toolCallsJSON := marshalOpt(m["tool_calls"])
		outputItemsJSON := marshalOpt(m["output_items"])
		// 命令输出可能按字节截断产生非法 UTF-8；落库前用替换符兜底，
		// 避免坏字节后续让 JSON 序列化 / 会话加载出现异常。
		content := strings.ToValidUTF8(stringOf(m["content"]), "\uFFFD")
		reasoning := strings.ToValidUTF8(stringOf(m["reasoning_content"]), "\uFFFD")
		sqliteDB.Exec(
			"INSERT INTO chat_messages (uid, session_id, role, content, tool_calls_json, tool_call_id, reasoning_content, output_items_json, synced) "+
				"VALUES (?,?,?,?,?,?,?,?,0)",
			orDefault(stringOf(m["uid"]), uid()), sessionID, stringOf(m["role"]),
			content, toolCallsJSON, stringOf(m["tool_call_id"]), reasoning, outputItemsJSON)
	}
	sqliteDB.Exec("UPDATE chat_sessions SET updated_at=CURRENT_TIMESTAMP, synced=0 WHERE id=?", sessionID)
	mu.Unlock()
	go SyncPending(nil)
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func stringOf(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func marshalOpt(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return string(b)
}

// LoadMessages 加载会话全部消息（配平工具调用后）
func LoadMessages(sessionID string) []map[string]any {
	mu.Lock()
	defer mu.Unlock()
	rows, err := sqliteDB.Query(
		"SELECT role, content, tool_calls_json, tool_call_id, reasoning_content, output_items_json "+
			"FROM chat_messages WHERE session_id=? ORDER BY id", sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var msgs []map[string]any
	for rows.Next() {
		var role string
		var content, toolCallsJSON, toolCallID, reasoning, outputItemsJSON sql.NullString
		if err := rows.Scan(&role, &content, &toolCallsJSON, &toolCallID, &reasoning, &outputItemsJSON); err != nil {
			continue
		}
		contentStr := strings.ToValidUTF8(content.String, "\uFFFD")
		r := chatRole(role)
		if role == InsertUserRole && strings.HasPrefix(contentStr, "<todo version=") {
			r = InsertUserRole
		}
		m := map[string]any{"role": r, "content": contentStr}
		if r == "assistant" {
			if toolCallsJSON.Valid && toolCallsJSON.String != "" {
				var tcs []map[string]any
				if json.Unmarshal([]byte(toolCallsJSON.String), &tcs) == nil && len(tcs) > 0 {
					m["tool_calls"] = tcs
				}
			}
			if reasoning.Valid && reasoning.String != "" {
				m["reasoning_content"] = reasoning.String
			}
			if outputItemsJSON.Valid && outputItemsJSON.String != "" {
				var items []map[string]any
				if json.Unmarshal([]byte(outputItemsJSON.String), &items) == nil && len(items) > 0 {
					m["output_items"] = items
				}
			}
		}
		if r == "tool" && toolCallID.Valid {
			m["tool_call_id"] = toolCallID.String
		}
		msgs = append(msgs, m)
	}
	msgs = SanitizeToolPairs(msgs)
	// 兜底：开头不能是孤立的 tool 结果或未配对的 tool_calls
	for len(msgs) > 0 {
		first := msgs[0]
		role, _ := first["role"].(string)
		if role == "tool" {
			msgs = msgs[1:]
			continue
		}
		if role == "assistant" && first["tool_calls"] != nil {
			msgs = msgs[1:]
			continue
		}
		break
	}
	return msgs
}

// HasMessageWithPrefix 会话中是否已有以 prefix 开头的内容
func HasMessageWithPrefix(sessionID, prefix string) bool {
	if prefix == "" {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	var one int
	return sqliteDB.QueryRow(
		"SELECT 1 FROM chat_messages WHERE session_id=? AND substr(content, 1, ?) = ? LIMIT 1",
		sessionID, len([]rune(prefix)), prefix).Scan(&one) == nil
}

// LoadInjectedContents 按 id 升序返回会话内以任一 prefix 开头的消息内容
func LoadInjectedContents(sessionID string, prefixes []string) []string {
	var ps []string
	for _, p := range prefixes {
		if p != "" {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		return nil
	}
	cond := strings.TrimSuffix(strings.Repeat(" substr(content, 1, ?) = ? OR", len(ps)), " OR")
	args := []any{sessionID}
	for _, p := range ps {
		args = append(args, len([]rune(p)), p)
	}
	mu.Lock()
	defer mu.Unlock()
	rows, err := sqliteDB.Query(
		"SELECT content FROM chat_messages WHERE session_id=? AND ("+cond+") ORDER BY id", args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c sql.NullString
		if rows.Scan(&c) == nil {
			out = append(out, c.String)
		}
	}
	return out
}

// ---------- 工具调用配对（历史合法性） ----------

func isFunctionCallItem(item map[string]any) bool {
	t, _ := item["type"].(string)
	return t == "function_call"
}

func toolCallID(tc map[string]any) string {
	if s, ok := tc["id"].(string); ok {
		return s
	}
	return ""
}

// StripToolCalls 摘掉单条 assistant 消息里的工具调用（含 output_items 中的 function_call）
func StripToolCalls(msg map[string]any) map[string]any {
	if msg == nil {
		return msg
	}
	calls := toCallList(msg["tool_calls"])
	items := toItemList(msg["output_items"])
	hasOrphan := false
	for _, it := range items {
		if isFunctionCallItem(it) {
			hasOrphan = true
			break
		}
	}
	if len(calls) == 0 && !hasOrphan {
		return msg
	}
	out := map[string]any{}
	for k, v := range msg {
		out[k] = v
	}
	if len(calls) > 0 {
		delete(out, "tool_calls")
	}
	if hasOrphan {
		var kept []map[string]any
		for _, it := range items {
			if !isFunctionCallItem(it) {
				kept = append(kept, it)
			}
		}
		if len(kept) > 0 {
			out["output_items"] = kept
		} else {
			delete(out, "output_items")
		}
	}
	return out
}

// SanitizeToolPairs 配平消息序列：摘掉"无人应答的调用"与"无对应调用的工具结果"
func SanitizeToolPairs(msgs []map[string]any) []map[string]any {
	declared := map[string]bool{}
	answered := map[string]bool{}
	for _, m := range msgs {
		role, _ := m["role"].(string)
		switch role {
		case "assistant":
			for _, tc := range toCallList(m["tool_calls"]) {
				if cid := toolCallID(tc); cid != "" {
					declared[cid] = true
				}
			}
			for _, it := range toItemList(m["output_items"]) {
				if isFunctionCallItem(it) {
					if cid, _ := it["call_id"].(string); cid != "" {
						declared[cid] = true
					}
				}
			}
		case "tool":
			if cid, _ := m["tool_call_id"].(string); cid != "" {
				answered[cid] = true
			}
		}
	}
	paired := map[string]bool{}
	for cid := range declared {
		if answered[cid] {
			paired[cid] = true
		}
	}
	var out []map[string]any
	for _, m := range msgs {
		role, _ := m["role"].(string)
		if role == "tool" {
			cid, _ := m["tool_call_id"].(string)
			if paired[cid] {
				out = append(out, m)
			}
			continue
		}
		if role != "assistant" {
			out = append(out, m)
			continue
		}
		var keptCalls []map[string]any
		for _, tc := range toCallList(m["tool_calls"]) {
			if paired[toolCallID(tc)] {
				keptCalls = append(keptCalls, tc)
			}
		}
		var keptItems []map[string]any
		hasPayload := false
		for _, it := range toItemList(m["output_items"]) {
			if !isFunctionCallItem(it) {
				keptItems = append(keptItems, it)
				hasPayload = true
			} else if cid, _ := it["call_id"].(string); paired[cid] {
				keptItems = append(keptItems, it)
			}
		}
		content, _ := m["content"].(string)
		if len(keptCalls) == 0 && !hasPayload && strings.TrimSpace(content) == "" {
			continue
		}
		newMsg := map[string]any{}
		for k, v := range m {
			newMsg[k] = v
		}
		if len(keptCalls) > 0 {
			newMsg["tool_calls"] = keptCalls
		} else {
			delete(newMsg, "tool_calls")
		}
		if len(keptItems) > 0 {
			newMsg["output_items"] = keptItems
		} else {
			delete(newMsg, "output_items")
		}
		out = append(out, newMsg)
	}
	return out
}

func toMapList(v any) []map[string]any {
	switch list := v.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, raw := range list {
			if m, ok := raw.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func toCallList(v any) []map[string]any { return toMapList(v) }

func toItemList(v any) []map[string]any { return toMapList(v) }

// ---------- 在线同步（SQLite → MySQL，幂等） ----------

// SyncPending 把 SQLite 中 synced=0 的会话/消息/工作状态推送到 MySQL
func SyncPending(sink events.Sink) {
	if !syncEnabled || mysqlDB == nil || sqliteDB == nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	type sessRow struct{ ID, Status, Created, Updated string }
	var sessions []sessRow
	if rows, err := sqliteDB.Query("SELECT id, status, created_at, updated_at FROM chat_sessions WHERE synced=0"); err == nil {
		for rows.Next() {
			var s sessRow
			if rows.Scan(&s.ID, &s.Status, &s.Created, &s.Updated) == nil {
				sessions = append(sessions, s)
			}
		}
		rows.Close()
	}

	type msgRow struct {
		ID        int64
		UID       string
		SessionID string
		Role      string
		Content   sql.NullString
		ToolCalls sql.NullString
		CallID    sql.NullString
		Reasoning sql.NullString
		OutItems  sql.NullString
		Created   string
	}
	var messages []msgRow
	if rows, err := sqliteDB.Query(
		"SELECT id, uid, session_id, role, content, tool_calls_json, tool_call_id, reasoning_content, output_items_json, created_at " +
			"FROM chat_messages WHERE synced=0 ORDER BY id"); err == nil {
		for rows.Next() {
			var m msgRow
			if rows.Scan(&m.ID, &m.UID, &m.SessionID, &m.Role, &m.Content, &m.ToolCalls,
				&m.CallID, &m.Reasoning, &m.OutItems, &m.Created) == nil {
				messages = append(messages, m)
			}
		}
		rows.Close()
	}

	type threadRow struct {
		ThreadID    string
		TodoVersion int
		Rev         int
		Created     string
		Updated     string
	}
	var threads []threadRow
	if rows, err := sqliteDB.Query(
		"SELECT thread_id, todo_version, rev, created_at, updated_at FROM work_threads WHERE synced=0"); err == nil {
		for rows.Next() {
			var t threadRow
			if rows.Scan(&t.ThreadID, &t.TodoVersion, &t.Rev, &t.Created, &t.Updated) == nil {
				threads = append(threads, t)
			}
		}
		rows.Close()
	}

	type workRow struct {
		SessionID            string
		ThreadID             string
		PinnedSummaryVersion sql.NullInt64
		PinnedAt             sql.NullString
		Rev                  int
	}
	var sessionWork []workRow
	if rows, err := sqliteDB.Query(
		"SELECT session_id, thread_id, pinned_summary_version, pinned_at, rev FROM session_work WHERE synced=0"); err == nil {
		for rows.Next() {
			var w workRow
			if rows.Scan(&w.SessionID, &w.ThreadID, &w.PinnedSummaryVersion, &w.PinnedAt, &w.Rev) == nil {
				sessionWork = append(sessionWork, w)
			}
		}
		rows.Close()
	}

	type todoSyncRow struct {
		UID         string
		ThreadID    string
		Number      int
		Content     string
		Status      string
		Position    int
		Created     string
		Updated     string
		CompletedAt sql.NullString
		DeletedAt   sql.NullString
		Rev         int
	}
	var todos []todoSyncRow
	if rows, err := sqliteDB.Query(
		"SELECT uid, thread_id, number, content, status, position, created_at, updated_at, " +
			"completed_at, deleted_at, rev FROM todo_items WHERE synced=0 ORDER BY rowid"); err == nil {
		for rows.Next() {
			var t todoSyncRow
			if rows.Scan(&t.UID, &t.ThreadID, &t.Number, &t.Content, &t.Status, &t.Position,
				&t.Created, &t.Updated, &t.CompletedAt, &t.DeletedAt, &t.Rev) == nil {
				todos = append(todos, t)
			}
		}
		rows.Close()
	}

	type summarySyncRow struct {
		UID       string
		ThreadID  string
		Version   int
		Content   string
		Source    string
		SessionID string
		Created   string
	}
	var summaries []summarySyncRow
	if rows, err := sqliteDB.Query(
		"SELECT uid, thread_id, version, content, source, session_id, created_at " +
			"FROM summary_versions WHERE synced=0 ORDER BY rowid"); err == nil {
		for rows.Next() {
			var sm summarySyncRow
			if rows.Scan(&sm.UID, &sm.ThreadID, &sm.Version, &sm.Content, &sm.Source, &sm.SessionID, &sm.Created) == nil {
				summaries = append(summaries, sm)
			}
		}
		rows.Close()
	}

	type handoffSyncRow struct {
		UID            string
		ThreadID       string
		SessionID      string
		Applied        int
		AppliedSession string
		AppliedAt      sql.NullString
		Reason         string
		Rev            int
		Created        string
		Updated        string
	}
	var handoffs []handoffSyncRow
	if rows, err := sqliteDB.Query(
		"SELECT uid, thread_id, session_id, applied, applied_session, applied_at, reason, rev, " +
			"created_at, updated_at FROM thread_handoffs WHERE synced=0"); err == nil {
		for rows.Next() {
			var h handoffSyncRow
			if rows.Scan(&h.UID, &h.ThreadID, &h.SessionID, &h.Applied, &h.AppliedSession,
				&h.AppliedAt, &h.Reason, &h.Rev, &h.Created, &h.Updated) == nil {
				handoffs = append(handoffs, h)
			}
		}
		rows.Close()
	}

	if len(sessions) == 0 && len(messages) == 0 && len(threads) == 0 && len(sessionWork) == 0 &&
		len(todos) == 0 && len(summaries) == 0 && len(handoffs) == 0 {
		return
	}

	tx, err := mysqlDB.Begin()
	if err != nil {
		events.Warning(sink, "同步到在线 MySQL 失败（数据已安全保存于本地 SQLite）： "+err.Error(), "mysql_sync_failed")
		return
	}
	for _, s := range sessions {
		tx.Exec("INSERT INTO chat_sessions (id, status, created_at, updated_at) VALUES (?,?,?,?) "+
			"ON DUPLICATE KEY UPDATE status=VALUES(status), updated_at=VALUES(updated_at)",
			s.ID, s.Status, s.Created, s.Updated)
	}
	for _, m := range messages {
		tx.Exec("INSERT INTO chat_messages (uid, session_id, role, content, tool_calls_json, tool_call_id, reasoning_content, output_items_json, created_at) "+
			"VALUES (?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE session_id=VALUES(session_id)",
			m.UID, m.SessionID, m.Role, nullIfEmpty(m.Content), nullIfEmpty(m.ToolCalls),
			nullIfEmpty(m.CallID), nullIfEmpty(m.Reasoning), nullIfEmpty(m.OutItems), m.Created)
	}
	for _, t := range threads {
		tx.Exec("INSERT INTO work_threads (thread_id, todo_version, rev, created_at, updated_at) "+
			"VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE "+
			"todo_version=IF(VALUES(rev) > rev, VALUES(todo_version), todo_version), "+
			"updated_at=IF(VALUES(rev) > rev, VALUES(updated_at), updated_at), "+
			"rev=GREATEST(rev, VALUES(rev))",
			t.ThreadID, t.TodoVersion, t.Rev, t.Created, t.Updated)
	}
	for _, w := range sessionWork {
		var pinned any
		if w.PinnedSummaryVersion.Valid {
			pinned = w.PinnedSummaryVersion.Int64
		}
		tx.Exec("INSERT INTO session_work (session_id, thread_id, pinned_summary_version, pinned_at, rev) "+
			"VALUES (?,?,?,?,?) ON DUPLICATE KEY UPDATE "+
			"thread_id=IF(VALUES(rev) > rev, VALUES(thread_id), thread_id), "+
			"pinned_summary_version=IF(VALUES(rev) > rev, VALUES(pinned_summary_version), pinned_summary_version), "+
			"pinned_at=IF(VALUES(rev) > rev, VALUES(pinned_at), pinned_at), "+
			"rev=GREATEST(rev, VALUES(rev))",
			w.SessionID, w.ThreadID, pinned, nullIfEmpty(w.PinnedAt), w.Rev)
	}
	for _, td := range todos {
		tx.Exec("INSERT INTO todo_items (uid, thread_id, number, content, status, position, "+
			"created_at, updated_at, completed_at, deleted_at, rev) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE "+
			"thread_id=IF(VALUES(rev) > rev, VALUES(thread_id), thread_id), "+
			"number=IF(VALUES(rev) > rev, VALUES(number), number), "+
			"content=IF(VALUES(rev) > rev, VALUES(content), content), "+
			"status=IF(VALUES(rev) > rev, VALUES(status), status), "+
			"position=IF(VALUES(rev) > rev, VALUES(position), position), "+
			"updated_at=IF(VALUES(rev) > rev, VALUES(updated_at), updated_at), "+
			"completed_at=IF(VALUES(rev) > rev, VALUES(completed_at), completed_at), "+
			"deleted_at=IF(VALUES(rev) > rev, VALUES(deleted_at), deleted_at), "+
			"rev=GREATEST(rev, VALUES(rev))",
			td.UID, td.ThreadID, td.Number, td.Content, td.Status, td.Position,
			td.Created, td.Updated, nullIfEmpty(td.CompletedAt), nullIfEmpty(td.DeletedAt), td.Rev)
	}
	for _, sm := range summaries {
		tx.Exec("INSERT INTO summary_versions (uid, thread_id, version, content, source, session_id, created_at) "+
			"VALUES (?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE uid=VALUES(uid)",
			sm.UID, sm.ThreadID, sm.Version, sm.Content, sm.Source, sm.SessionID, sm.Created)
	}
	for _, h := range handoffs {
		tx.Exec("INSERT INTO thread_handoffs (uid, thread_id, session_id, applied, "+
			"applied_session, applied_at, reason, rev, created_at, updated_at) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE "+
			"thread_id=IF(VALUES(rev) > rev, VALUES(thread_id), thread_id), "+
			"session_id=IF(VALUES(rev) > rev, VALUES(session_id), session_id), "+
			"applied=IF(VALUES(rev) > rev, VALUES(applied), applied), "+
			"applied_session=IF(VALUES(rev) > rev, VALUES(applied_session), applied_session), "+
			"applied_at=IF(VALUES(rev) > rev, VALUES(applied_at), applied_at), "+
			"reason=IF(VALUES(rev) > rev, VALUES(reason), reason), "+
			"updated_at=IF(VALUES(rev) > rev, VALUES(updated_at), updated_at), "+
			"rev=GREATEST(rev, VALUES(rev))",
			h.UID, h.ThreadID, h.SessionID, h.Applied, h.AppliedSession,
			nullIfEmpty(h.AppliedAt), h.Reason, h.Rev, h.Created, h.Updated)
	}
	if err := tx.Commit(); err != nil {
		events.Warning(sink, "同步到在线 MySQL 失败（数据已安全保存于本地 SQLite）： "+err.Error(), "mysql_sync_failed")
		return
	}
	for _, s := range sessions {
		sqliteDB.Exec("UPDATE chat_sessions SET synced=1 WHERE id=?", s.ID)
	}
	for _, m := range messages {
		sqliteDB.Exec("UPDATE chat_messages SET synced=1 WHERE id=?", m.ID)
	}
	for _, t := range threads {
		sqliteDB.Exec("UPDATE work_threads SET synced=1 WHERE thread_id=? AND rev=?", t.ThreadID, t.Rev)
	}
	for _, w := range sessionWork {
		sqliteDB.Exec("UPDATE session_work SET synced=1 WHERE session_id=? AND rev=?", w.SessionID, w.Rev)
	}
	for _, td := range todos {
		sqliteDB.Exec("UPDATE todo_items SET synced=1 WHERE uid=? AND rev=?", td.UID, td.Rev)
	}
	for _, sm := range summaries {
		sqliteDB.Exec("UPDATE summary_versions SET synced=1 WHERE uid=?", sm.UID)
	}
	for _, h := range handoffs {
		sqliteDB.Exec("UPDATE thread_handoffs SET synced=1 WHERE uid=? AND rev=?", h.UID, h.Rev)
	}
}

func nullIfEmpty(v sql.NullString) any {
	if v.Valid && v.String != "" {
		return v.String
	}
	return nil
}

// nowStamp SQLite CURRENT_TIMESTAMP 格式（UTC）
func NowStamp() string {
	return time.Now().UTC().Format("2006-01-02 15:04:05")
}
