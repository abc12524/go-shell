package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"go-shell/internal/config"
)

func setupTestDB(t *testing.T) {
	t.Helper()
	oldPath, oldOnline := config.SQLitePath, config.DBOnline
	config.SQLitePath = filepath.Join(t.TempDir(), "work_test.db")
	config.DBOnline = false
	mu.Lock()
	if sqliteDB != nil {
		_ = sqliteDB.Close()
		sqliteDB = nil
	}
	ready = false
	syncEnabled = false
	mu.Unlock()
	if err := ResolveBackend(nil); err != nil {
		t.Fatalf("初始化 DB 失败：%v", err)
	}
	t.Cleanup(func() {
		mu.Lock()
		if sqliteDB != nil {
			_ = sqliteDB.Close()
			sqliteDB = nil
		}
		ready = false
		syncEnabled = false
		mu.Unlock()
		config.SQLitePath = oldPath
		config.DBOnline = oldOnline
	})
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return -1
}

func TestTodoWorkStateAndVersionConflictAndDelete(t *testing.T) {
	setupTestDB(t)
	work, err := EnsureSessionWork("todo-sess", nil, nil)
	if err != nil || work == nil {
		t.Fatalf("EnsureSessionWork 失败：%v", err)
	}
	threadID := work["thread_id"].(string)
	if threadID == "" {
		t.Fatal("应自动创建线程")
	}

	res, err := AddTodoItems(threadID, []any{
		map[string]any{"content": "task one"},
		map[string]any{"content": "task two"},
	}, nil)
	if err != nil {
		t.Fatalf("add 失败：%v", err)
	}
	if intFromAny(res["version"]) != 1 {
		t.Fatalf("版本应为 1：%#v", res)
	}
	counts := res["counts"].(map[string]int)
	if counts["pending"] != 2 || counts["active"] != 2 || counts["total"] != 2 {
		t.Fatalf("计数不符：%#v", counts)
	}
	changes := res["changes"].([]map[string]any)
	if len(changes) != 2 || changes[0]["number"] != 1 || changes[1]["id"] != "#2" {
		t.Fatalf("changes 不符：%#v", changes)
	}

	zero := 0
	_, err = AddTodoItems(threadID, []any{map[string]any{"content": "x"}}, &zero)
	var vc *VersionConflict
	if !errors.As(err, &vc) || vc.CurrentVersion != 1 {
		t.Fatalf("应返回版本冲突 current=1：%v", err)
	}

	v1 := 1
	upd, err := UpdateTodoItems(threadID, []map[string]any{
		{"id": "#1", "status": "done"},
	}, &v1, true)
	if err != nil {
		t.Fatalf("update 失败：%v", err)
	}
	if intFromAny(upd["version"]) != 2 {
		t.Fatalf("update 版本应为 2：%#v", upd)
	}
	list := ListTodoItems(threadID, false)
	items := list["items"].([]map[string]any)
	if items[0]["status"] != "done" || items[0]["completed_at"] == nil {
		t.Fatalf("done 后 completed_at 应非空：%#v", items[0])
	}
	if items[1]["status"] != "pending" || items[1]["completed_at"] != nil {
		t.Fatalf("pending 项 completed_at 应为空：%#v", items[1])
	}

	v2 := 2
	if _, err := UpdateTodoItems(threadID, []map[string]any{
		{"id": 1, "status": "in_progress"},
	}, &v2, true); err != nil {
		t.Fatalf("update in_progress 失败：%v", err)
	}
	items = ListTodoItems(threadID, false)["items"].([]map[string]any)
	if items[0]["status"] != "in_progress" || items[0]["completed_at"] != nil {
		t.Fatalf("非 done 应清空 completed_at：%#v", items[0])
	}

	// 无变化不应递增版本
	v3 := 3
	same, err := UpdateTodoItems(threadID, []map[string]any{
		{"id": "#1", "status": "in_progress"},
	}, &v3, true)
	if err != nil {
		t.Fatalf("no-op update 失败：%v", err)
	}
	if intFromAny(same["version"]) != 3 || len(same["changes"].([]map[string]any)) != 0 {
		t.Fatalf("无变化不应递增版本：%#v", same)
	}
	// 缺 base_version
	if _, err := UpdateTodoItems(threadID, []map[string]any{
		{"id": "#1", "status": "pending"},
	}, nil, true); err == nil {
		t.Fatal("require_base 缺 base_version 应报错")
	} else {
		var wse *WorkStateError
		if !errors.As(err, &wse) || wse.Code != "missing_base_version" {
			t.Fatalf("错误码不符：%v", err)
		}
	}
	// 非法状态
	if _, err := UpdateTodoItems(threadID, []map[string]any{
		{"id": "#1", "status": "bogus"},
	}, &v3, true); err == nil {
		t.Fatal("非法状态应报错")
	} else {
		var wse *WorkStateError
		if !errors.As(err, &wse) || wse.Code != "invalid_status" {
			t.Fatalf("错误码不符：%v", err)
		}
	}
	// 删除写墓碑
	del, err := DeleteTodoItem(threadID, "2", nil)
	if err != nil {
		t.Fatalf("delete 失败：%v", err)
	}
	if intFromAny(del["version"]) != 4 {
		t.Fatalf("删除后版本应为 4：%#v", del)
	}
	if len(ListTodoItems(threadID, false)["items"].([]map[string]any)) != 1 {
		t.Fatal("删除后默认列表应只剩 1 项")
	}
	all := ListTodoItems(threadID, true)["items"].([]map[string]any)
	if len(all) != 2 || all[1]["deleted_at"] == nil {
		t.Fatalf("includeDeleted 应含墓碑与 deleted_at：%#v", all)
	}
	// uid 查找
	res2, err := AddTodoItems(threadID, []any{map[string]any{"content": "by uid"}}, nil)
	if err != nil {
		t.Fatalf("add2 失败：%v", err)
	}
	uidItem := res2["changes"].([]map[string]any)[0]["uid"].(string)
	v5 := 5
	if _, err := UpdateTodoItems(threadID, []map[string]any{
		{"id": uidItem, "content": "by uid updated"},
	}, &v5, true); err != nil {
		t.Fatalf("按 uid 更新失败：%v", err)
	}
}

func TestSummaryAndHandoffClaimAndPrune(t *testing.T) {
	setupTestDB(t)
	work, _ := EnsureSessionWork("sum-sess", nil, nil)
	threadID := work["thread_id"].(string)

	s1, err := SaveSummary(threadID, "v1 content", SourceModelEdit, "sum-sess", nil)
	if err != nil || s1.Version != 1 {
		t.Fatalf("保存 v1 失败：%v %#v", err, s1)
	}
	one := 1
	s2, err := SaveSummary(threadID, "v2 content", SourceModelEdit, "sum-sess", &one)
	if err != nil || s2.Version != 2 {
		t.Fatalf("保存 v2 失败：%v %#v", err, s2)
	}
	if _, err := SaveSummary(threadID, "conflict", SourceModelEdit, "sum-sess", &one); err == nil {
		t.Fatal("expected_version=1 应冲突")
	} else {
		var vc *VersionConflict
		if !errors.As(err, &vc) || vc.CurrentVersion != 2 {
			t.Fatalf("冲突当前版本应为 2：%v", err)
		}
	}
	cur, ok := GetCurrentSummary(threadID)
	if !ok || cur.Version != 2 || cur.Content != "v2 content" {
		t.Fatalf("当前摘要不符：%#v", cur)
	}
	if versions := ListSummaryVersions(threadID); len(versions) != 2 {
		t.Fatalf("摘要版本数应为 2：%#v", versions)
	}

	saved, err := SaveSummaryAndHandoff(threadID, "handoff summary", SourceModelCompress, "sum-sess", "compress")
	if err != nil || saved.Summary.Version != 3 || saved.Handoff.UID == "" {
		t.Fatalf("SaveSummaryAndHandoff 失败：%v %#v", err, saved)
	}
	h, ok := PendingHandoff()
	if !ok {
		t.Fatal("应存在待生效交接")
	}
	if h.UID != saved.Handoff.UID || h.ThreadID != threadID || h.SummaryVersion != 3 ||
		h.Content != "handoff summary" || h.Length == 0 || h.Reason != "compress" {
		t.Fatalf("待生效交接字段不符：%#v", h)
	}

	claimed := ClaimHandoff(h.UID, "sum-claim")
	if claimed == nil || claimed["already_applied"].(bool) {
		t.Fatalf("ClaimHandoff 首次接走失败：%#v", claimed)
	}
	if intFromAny(claimed["summary_version"]) != 3 || intFromAny(claimed["pinned_summary_version"]) != 3 {
		t.Fatalf("ClaimHandoff 固定版本不符：%#v", claimed)
	}
	works := GetSessionWork("sum-claim")
	if works == nil || works["thread_id"] != threadID || intFromAny(works["pinned_summary_version"]) != 3 {
		t.Fatalf("会话线程继承/固定版本不符：%#v", works)
	}
	if _, ok := PendingHandoff(); ok {
		t.Fatal("交接接走后不应再 pending")
	}
	claimedAgain := ClaimHandoff(h.UID, "sum-claim-2")
	if claimedAgain == nil || !claimedAgain["already_applied"].(bool) || intFromAny(claimedAgain["summary_version"]) != 3 {
		t.Fatalf("重复接走应返回 already_applied：%#v", claimedAgain)
	}

	// prune：最新 1 个 + 被 session_work 固定的版本
	SetSessionPinnedSummary("sum-claim", 1)
	if _, err := SaveSummary(threadID, "v4 content", SourceModelEdit, "sum-sess", nil); err != nil {
		t.Fatalf("保存 v4 失败：%v", err)
	}
	keepOne := 1
	PruneSummaryVersions(threadID, &keepOne)
	if _, ok := GetSummaryVersion(threadID, 1); !ok {
		t.Fatal("被固定的 v1 应保留")
	}
	if _, ok := GetSummaryVersion(threadID, 4); !ok {
		t.Fatal("最新 v4 应保留")
	}
	if _, ok := GetSummaryVersion(threadID, 2); ok {
		t.Fatal("未被固定且非最新的 v2 应被清理")
	}
}

func TestLegacyHandoffMigrationIdempotent(t *testing.T) {
	setupTestDB(t)
	_, err := sqliteDB.Exec(
		"INSERT INTO chat_messages (uid, session_id, role, content, synced) VALUES (?,?,?,?,0)",
		"legacy-msg-1", "legacy-sess", InsertUserRole,
		HandoffOpen+"\n旧交接正文\n"+HandoffClose)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyHandoffs(sqliteDB); err != nil {
		t.Fatalf("首次迁移失败：%v", err)
	}
	if err := migrateLegacyHandoffs(sqliteDB); err != nil {
		t.Fatalf("二次迁移失败：%v", err)
	}
	h, ok := PendingHandoff()
	if !ok {
		t.Fatal("迁移后应有待生效 legacy 交接")
	}
	if h.Content != "旧交接正文" || h.Reason != "legacy_import" || h.ThreadID == "" {
		t.Fatalf("legacy 交接字段不符：%#v", h)
	}
	versions := ListSummaryVersions(h.ThreadID)
	if len(versions) != 1 {
		t.Fatalf("幂等迁移后应只有 1 个摘要版本：%#v", versions)
	}
	if versions[0]["source"] != SourceLegacyImport || versions[0]["version"] != 1 {
		t.Fatalf("legacy 摘要版本字段不符：%#v", versions[0])
	}
	var pendingCount int
	if err := sqliteDB.QueryRow(
		"SELECT COUNT(*) FROM thread_handoffs WHERE thread_id=? AND applied=0",
		h.ThreadID).Scan(&pendingCount); err != nil {
		t.Fatal(err)
	}
	if pendingCount != 1 {
		t.Fatalf("重复迁移不应创建多条待生效交接：%d", pendingCount)
	}

	// 已生效的旧历史：只导入摘要版本并固定给目标会话，不再重新注入
	if _, err := sqliteDB.Exec(
		"INSERT INTO handoff_applied (uid, applied_session) VALUES (?,?)",
		"legacy-msg-2", "legacy-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := sqliteDB.Exec(
		"INSERT INTO chat_messages (uid, session_id, role, content, synced) VALUES (?,?,?,?,0)",
		"legacy-msg-2", "legacy-sess-2", InsertUserRole,
		HandoffOpen+"\n已生效交接\n"+HandoffClose); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyHandoffs(sqliteDB); err != nil {
		t.Fatalf("迁移已生效历史失败：%v", err)
	}
	targetWork := GetSessionWork("legacy-target")
	if targetWork == nil || intFromAny(targetWork["pinned_summary_version"]) != 1 {
		t.Fatalf("目标会话应固定 legacy 摘要 v1：%#v", targetWork)
	}
	threadID := targetWork["thread_id"].(string)
	var pendingApplied int
	if err := sqliteDB.QueryRow(
		"SELECT COUNT(*) FROM thread_handoffs WHERE thread_id=? AND applied=0",
		threadID).Scan(&pendingApplied); err != nil {
		t.Fatal(err)
	}
	if pendingApplied != 0 {
		t.Fatalf("已生效旧历史不应产生待生效交接：%d", pendingApplied)
	}
}

func TestLegacySchemaAutoAddsColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_schema.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
CREATE TABLE chat_sessions (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL DEFAULT 'active',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE chat_messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    role TEXT NOT NULL,
    content TEXT NULL,
    tool_calls_json TEXT NULL,
    tool_call_id TEXT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE handoff_applied (
    uid TEXT PRIMARY KEY,
    applied_session TEXT NOT NULL DEFAULT '',
    applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO chat_sessions (id) VALUES ('old1');
INSERT INTO chat_messages (session_id, role, content) VALUES
    ('old1', 'insert_user', '<history>
旧交接文档
</history>');
`)
	if err != nil {
		raw.Close()
		t.Fatal(err)
	}
	raw.Close()

	oldPath, oldOnline := config.SQLitePath, config.DBOnline
	config.SQLitePath = path
	config.DBOnline = false
	mu.Lock()
	if sqliteDB != nil {
		_ = sqliteDB.Close()
		sqliteDB = nil
	}
	ready = false
	syncEnabled = false
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		if sqliteDB != nil {
			_ = sqliteDB.Close()
			sqliteDB = nil
		}
		ready = false
		syncEnabled = false
		mu.Unlock()
		config.SQLitePath = oldPath
		config.DBOnline = oldOnline
	})
	if err := ResolveBackend(nil); err != nil {
		t.Fatalf("旧库初始化失败：%v", err)
	}
	var reasoning, outputItems, uidVal sql.NullString
	var msgSynced, sessSynced int
	if err := sqliteDB.QueryRow(
		"SELECT reasoning_content, output_items_json, uid, synced FROM chat_messages LIMIT 1").
		Scan(&reasoning, &outputItems, &uidVal, &msgSynced); err != nil {
		t.Fatalf("旧表缺少补齐列：%v", err)
	}
	if uidVal.String != "legacy-1" {
		t.Fatalf("旧消息补 uid 不符：%q", uidVal.String)
	}
	if err := sqliteDB.QueryRow("SELECT synced FROM chat_sessions LIMIT 1").Scan(&sessSynced); err != nil {
		t.Fatalf("chat_sessions 缺少 synced 列：%v", err)
	}
	h, ok := PendingHandoff()
	if !ok || h.Content != "旧交接文档" || h.Reason != SourceLegacyImport {
		t.Fatalf("旧表结构迁移后应导入待生效交接：%#v ok=%v", h, ok)
	}
}
