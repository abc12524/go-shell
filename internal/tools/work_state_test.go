package tools

import (
	"path/filepath"
	"strings"
	"testing"

	"go-shell/internal/config"
	"go-shell/internal/db"
)

func TestBuildTodoBlockFromItemsBudgetAndEscape(t *testing.T) {
	if block := BuildTodoBlockFromItems([]map[string]any{
		{"number": 1, "content": "done", "status": "done"},
	}, 3, nil, 20, 2000); block != "" {
		t.Fatalf("无 pending/in_progress 应返回空串：%q", block)
	}
	items := []map[string]any{
		{"number": 1, "content": "进行 <x> & y\nline2", "status": "in_progress"},
		{"number": 2, "content": "待处理任务一", "status": "pending"},
		{"number": 3, "content": "待处理任务二", "status": "pending"},
		{"number": 4, "content": "已经做完", "status": "done"},
	}
	block := BuildTodoBlockFromItems(items, 5, nil, 2, 400)
	if !strings.HasPrefix(block, "<todo version=\"5\">\n") || !strings.HasSuffix(block, "\n</todo>") {
		t.Fatalf("块头尾不符：%q", block)
	}
	if !strings.Contains(block, "#1 [进行中] 进行 &lt;x&gt; &amp; y line2") {
		t.Fatalf("in_progress 行/转义不符：%q", block)
	}
	if !strings.Contains(block, "#2 [待处理] 待处理任务一") {
		t.Fatalf("pending 首项不符：%q", block)
	}
	if strings.Contains(block, "待处理任务二") || strings.Contains(block, "已经做完") {
		t.Fatalf("超预算项不应展示：%q", block)
	}
	if !strings.Contains(block, "（另有 1 项未展示（含 1 项已完成）；完整清单可用 work_state 查看）") {
		t.Fatalf("footer 不符：%q", block)
	}

	// 字符预算截断：单个超长 pending 应带明确截断标记
	longText := strings.Repeat("长", 300)
	block2 := BuildTodoBlockFromItems([]map[string]any{
		{"number": 1, "content": longText, "status": "pending"},
	}, 1, nil, 20, 150)
	if !strings.Contains(block2, "…（已截断）") {
		t.Fatalf("超长待处理应截断：%q", block2)
	}
	if len([]rune(block2)) > 150 {
		t.Fatalf("注入块超出预算：%d > 150", len([]rune(block2)))
	}

	// in_progress 不丢弃、不截断
	block3 := BuildTodoBlockFromItems([]map[string]any{
		{"number": 1, "content": longText, "status": "in_progress"},
	}, 1, nil, 20, 300)
	if !strings.Contains(block3, "#1 [进行中] "+longText) {
		t.Fatalf("in_progress 不应被截断：%q", block3)
	}
}

func TestWorkStateToolFlow(t *testing.T) {
	oldPath, oldOnline := config.SQLitePath, config.DBOnline
	config.SQLitePath = filepath.Join(t.TempDir(), "work_state.db")
	config.DBOnline = false
	t.Cleanup(func() {
		config.SQLitePath = oldPath
		config.DBOnline = oldOnline
	})
	if err := db.ResolveBackend(nil); err != nil {
		t.Fatalf("初始化 DB 失败：%v", err)
	}
	sessionID := "test-work-state-session"
	db.CreateSession(sessionID)

	// todo_add: 单条 content 兼容
	env := decodeEnvelope(t, WorkState(map[string]any{"action": "todo_add", "content": "第一项"}, sessionID))
	if env["status"] != "ok" {
		t.Fatalf("todo_add 失败：%#v", env)
	}
	result := env["result"].(map[string]any)
	if result["version"].(float64) != 1 {
		t.Fatalf("todo_add 版本不符：%#v", result)
	}
	// todo_list
	env = decodeEnvelope(t, WorkState(map[string]any{"action": "todo_list"}, sessionID))
	result = env["result"].(map[string]any)
	items := result["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != "#1" {
		t.Fatalf("todo_list 不符：%#v", result)
	}
	// todo_update 缺 base_version
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "todo_update", "id": 1, "status": "done", "base_version": 1,
	}, sessionID))
	if env["status"] != "ok" {
		t.Fatalf("todo_update 失败：%#v", env)
	}
	result = env["result"].(map[string]any)
	if result["version"].(float64) != 2 {
		t.Fatalf("todo_update 版本不符：%#v", result)
	}
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "todo_update", "id": 1, "status": "pending",
	}, sessionID))
	if env["code"] != "missing_base_version" {
		t.Fatalf("缺 base_version 应报 missing_base_version：%#v", env)
	}
	// 版本冲突
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "todo_update", "id": 1, "status": "pending", "base_version": 1,
	}, sessionID))
	if env["code"] != "version_conflict" || env["current_version"].(float64) != 2 {
		t.Fatalf("版本冲突返回不符：%#v", env)
	}

	// summary_edit 缺 base
	env = decodeEnvelope(t, WorkState(map[string]any{"action": "summary_edit", "new_text": "alpha"}, sessionID))
	if env["code"] != "missing_base_version" {
		t.Fatalf("summary_edit 缺 base_version 应报错：%#v", env)
	}
	// 追加
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_edit", "base_version": 0, "new_text": "alpha",
	}, sessionID))
	if env["status"] != "ok" {
		t.Fatalf("summary_edit 追加失败：%#v", env)
	}
	res := env["result"].(map[string]any)
	if res["version"].(float64) != 1 || res["source"] != db.SourceModelEdit {
		t.Fatalf("summary_edit 结果不符：%#v", res)
	}
	// 局部替换
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_edit", "base_version": 1, "old_text": "alpha", "new_text": "beta",
	}, sessionID))
	if env["status"] != "ok" {
		t.Fatalf("summary_edit 替换失败：%#v", env)
	}
	if env["result"].(map[string]any)["version"].(float64) != 2 {
		t.Fatalf("summary_edit 版本应为 2：%#v", env)
	}
	// 分页
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_get", "offset": 0, "max_chars": 2,
	}, sessionID))
	res = env["result"].(map[string]any)
	if res["content"] != "be" || res["next_offset"].(float64) != 2 || res["total_chars"].(float64) != 4 {
		t.Fatalf("分页不符：%#v", res)
	}
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_get", "offset": 2, "max_chars": 2,
	}, sessionID))
	res = env["result"].(map[string]any)
	if res["content"] != "ta" || res["next_offset"] != nil {
		t.Fatalf("末页分页不符：%#v", res)
	}
	// old_text 未找到 / 不唯一
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_edit", "base_version": 2, "old_text": "不存在",
	}, sessionID))
	if env["code"] != "old_text_not_found" {
		t.Fatalf("应报 old_text_not_found：%#v", env)
	}
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_edit", "base_version": 2, "new_text": "xixix",
	}, sessionID))
	if env["status"] != "ok" || env["result"].(map[string]any)["version"].(float64) != 3 {
		t.Fatalf("追加 xixix 失败：%#v", env)
	}
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_edit", "base_version": 3, "old_text": "xi", "new_text": "y",
	}, sessionID))
	if env["code"] != "old_text_not_unique" || env["matches"].(float64) != 2 {
		t.Fatalf("应报 old_text_not_unique matches=2：%#v", env)
	}
	// 摘要版本冲突
	env = decodeEnvelope(t, WorkState(map[string]any{
		"action": "summary_edit", "base_version": 1, "new_text": "z",
	}, sessionID))
	if env["code"] != "version_conflict" || env["current_version"].(float64) != 3 {
		t.Fatalf("摘要版本冲突返回不符：%#v", env)
	}
	// 分页偏移参数校验
	env = decodeEnvelope(t, WorkState(map[string]any{"action": "summary_get", "offset": -1}, sessionID))
	if env["code"] != "bad_request" {
		t.Fatalf("负 offset 应报 bad_request：%#v", env)
	}
}
