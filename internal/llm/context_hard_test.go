package llm

import (
	"strings"
	"testing"

	"go-shell/internal/config"
	"go-shell/internal/db"
	"go-shell/internal/events"
)

func withContextConfig(t *testing.T) {
	t.Helper()
	old := []any{
		config.ContextWindowTokens, config.ContextCompactThreshold, config.ContextCompactRepeatStep,
		config.ContextAutoCompress, config.ContextHardPercent,
		config.ContextKeepMessages, config.ContextKeepToolChars,
		config.ContextKeepToolTailChars, config.ContextPruneToolOnHard,
		config.ContextLocalCompressMaxRetries,
	}
	t.Cleanup(func() {
		config.ContextWindowTokens = old[0].(int)
		config.ContextCompactThreshold = old[1].(float64)
		config.ContextCompactRepeatStep = old[2].(float64)
		config.ContextAutoCompress = old[3].(bool)
		config.ContextHardPercent = old[4].(float64)
		config.ContextKeepMessages = old[5].(int)
		config.ContextKeepToolChars = old[6].(int)
		config.ContextKeepToolTailChars = old[7].(int)
		config.ContextPruneToolOnHard = old[8].(bool)
		config.ContextLocalCompressMaxRetries = old[9].(int)
	})
	config.ContextWindowTokens = 1_000_000
	config.ContextCompactThreshold = 0.30
	config.ContextCompactRepeatStep = 0.10
	config.ContextAutoCompress = true
	config.ContextHardPercent = 0.50
	config.ContextKeepMessages = 8
	config.ContextKeepToolChars = 4000
	config.ContextKeepToolTailChars = 800
	config.ContextPruneToolOnHard = true
	config.ContextLocalCompressMaxRetries = 1
}

func TestSnapshotForContextAndHardDue(t *testing.T) {
	withContextConfig(t)
	usage := &Usage{PromptTokens: 400_000, CompletionTokens: 100_000}
	extra := []map[string]any{{"role": "user", "content": strings.Repeat("x", 3500)}}
	snap := snapshotForContext(nil, usage, extra)
	if snap.Used <= 500_000 {
		t.Fatalf("usage 基线应加额外消息估算：%+v", snap)
	}
	if snap.Limit != 1_000_000 {
		t.Fatalf("limit=%d", snap.Limit)
	}
	if !hardDue(snap) {
		t.Fatalf("500000+ 应已达硬水位：%+v", snap)
	}
	noUsage := snapshotForContext([]map[string]any{{"role": "user", "content": "hello"}}, nil, nil)
	if noUsage.Used <= 0 || noUsage.Limit != 1_000_000 {
		t.Fatalf("无 usage 应按 messages 估算：%+v", noUsage)
	}
	config.ContextAutoCompress = false
	if hardDue(ContextSnapshot{Used: 900_000, Limit: 1_000_000, Percent: 0.9}) {
		t.Fatal("关闭自动压缩后不应触发硬水位")
	}
	config.ContextAutoCompress = true
	config.ContextHardPercent = 1.5
	if hardDue(ContextSnapshot{Percent: 0.9}) {
		t.Fatal("非法硬水位不应触发")
	}
	config.ContextHardPercent = 0.50
	if hardDue(ContextSnapshot{Percent: 0.49}) {
		t.Fatal("未到硬水位不应触发")
	}
}

func TestBuildHardHintAndSoftHint(t *testing.T) {
	withContextConfig(t)
	hard := buildHardHint(ContextSnapshot{Used: 500_000, Limit: 1_000_000, Percent: 0.50})
	if !strings.Contains(hard, "<context_hard_watermark>") || !strings.Contains(hard, "50.0%") {
		t.Fatalf("硬水位提示不符：%s", hard)
	}
	if !strings.Contains(hard, "500,000 / 1,000,000 tokens") {
		t.Fatalf("硬水位 token 千分位不符：%s", hard)
	}
	if !strings.Contains(hard, "不要复制 todo 待办正文") {
		t.Fatalf("硬水位提示缺少 todo 说明：%s", hard)
	}
	soft := buildContextHint(ContextSnapshot{Used: 300_000, Limit: 1_000_000, Percent: 0.30})
	if !strings.Contains(soft, "<context_budget>") || !strings.Contains(soft, "不要复制待办正文") {
		t.Fatalf("软提醒文案不符：%s", soft)
	}
	if !strings.Contains(soft, "300,000 / 1,000,000 tokens") {
		t.Fatalf("软提醒千分位不符：%s", soft)
	}
}

func TestLocalSummaryExcludesTodoBlocksAndTodoTools(t *testing.T) {
	withContextConfig(t)
	messages := []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "请帮我修复构建问题"},
		{"role": db.InsertUserRole, "content": "<todo version=\"3\">\n#1 [待处理] 机密待办正文\n</todo>"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{{
			"id": "c1", "type": "function",
			"function": map[string]any{"name": "work_state", "arguments": `{"action":"todo_list"}`},
		}}},
		{"role": "tool", "tool_call_id": "c1", "content": `{"status":"ok","result":{"kind":"todo","items":[{"content":"SECRET_TODO_RESULT"}]}}`},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{{
			"id": "c2", "type": "function",
			"function": map[string]any{"name": "execute_system_command", "arguments": `{"command":"make"}`},
		}}},
		{"role": "tool", "tool_call_id": "c2", "content": `{"status":"ok","result":{"output":"BUILD_OK_OUTPUT"}}`},
		{"role": "assistant", "content": "已完成修复并验证"},
	}
	snap := ContextSnapshot{Used: 600_000, Limit: 1_000_000, Percent: 0.60}
	summary := buildLocalSummary(messages, &snap)
	if !strings.Contains(summary, "## 自动上下文压缩摘要") {
		t.Fatalf("缺少标题：%s", summary)
	}
	if !strings.Contains(summary, "请帮我修复构建问题") {
		t.Fatalf("缺少最近用户请求：%s", summary)
	}
	if !strings.Contains(summary, "BUILD_OK_OUTPUT") || !strings.Contains(summary, "execute_system_command") {
		t.Fatalf("缺少关键工具结果：%s", summary)
	}
	if !strings.Contains(summary, "已完成修复并验证") {
		t.Fatalf("缺少助手进展：%s", summary)
	}
	if strings.Contains(summary, "机密待办正文") || strings.Contains(summary, "SECRET_TODO_RESULT") {
		t.Fatalf("摘要不应包含 todo 块或 todo 结果：%s", summary)
	}
	if !strings.Contains(summary, "60.0%") || !strings.Contains(summary, "原消息数 8") {
		t.Fatalf("缺少触发水位/消息数：%s", summary)
	}
}

func TestRebuildMessagesKeepsToolUnitsAndDropsTodo(t *testing.T) {
	withContextConfig(t)
	bigTool := strings.Repeat("A", 5000)
	messages := []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "old question"},
		{"role": db.InsertUserRole, "content": "<todo version=\"1\">\n#1 [待处理] old todo\n</todo>", "_attach": "todo"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{{
			"id": "call_old", "type": "function",
			"function": map[string]any{"name": "execute_system_command", "arguments": `{"command":"old"}`},
		}}},
		{"role": "tool", "tool_call_id": "call_old", "content": "old tool result"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{{
			"id": "call_new", "type": "function",
			"function": map[string]any{"name": "execute_system_command", "arguments": `{"command":"new"}`},
		}}},
		{"role": "tool", "tool_call_id": "call_new", "content": bigTool},
	}
	origLen := len(messages)
	keep := 1
	maxTool := 500
	out := rebuildMessages(messages, "交接摘要内容", RebuildOptions{
		KeepRecent:   &keep,
		MaxToolChars: &maxTool,
		Reason:       "manual",
		Limit:        1_000_000,
	})
	if len(messages) != origLen {
		t.Fatal("rebuild 不应修改入参切片长度")
	}
	if out[0]["role"] != "system" || out[0]["content"] != "sys" {
		t.Fatalf("system 应保留在最前：%#v", out[0])
	}
	if out[1]["role"] != db.InsertUserRole {
		t.Fatalf("第二条应为 insert_user 摘要：%#v", out[1])
	}
	historyContent, _ := out[1]["content"].(string)
	if !strings.HasPrefix(historyContent, "<history>\n") || !strings.HasSuffix(historyContent, "\n</history>") ||
		!strings.Contains(historyContent, "交接摘要内容") {
		t.Fatalf("摘要消息格式不符：%q", historyContent)
	}
	// 旧 todo 块应被丢弃
	for _, m := range out {
		if content, _ := m["content"].(string); strings.HasPrefix(content, "<todo version=") {
			t.Fatalf("旧 todo 块未丢弃：%s", content)
		}
	}
	// 只保留最后一个单元（assistant tool_calls + 紧随 tool 结果），且不拆散
	if len(out) != 4 {
		t.Fatalf("保留单元数不符，len=%d：%#v", len(out), out)
	}
	if out[2]["role"] != "assistant" || out[3]["role"] != "tool" {
		t.Fatalf("tool_calls 与 tool 结果应成对保留：%#v / %#v", out[2], out[3])
	}
	if out[3]["tool_call_id"] != "call_new" {
		t.Fatalf("保留的 tool 单元不唯一：%#v", out[3])
	}
	toolText, _ := out[3]["content"].(string)
	if !strings.Contains(toolText, "上下文压缩：工具结果已截断，原 5000 字符") {
		t.Fatalf("超长 tool 结果应截断并带标记：%q", toolText)
	}
	if strings.Contains(fmtAny(out), "call_old") {
		t.Fatal("最旧单元应被丢弃")
	}
}

func fmtAny(v any) string {
	b, _ := marshalJSON(v)
	return string(b)
}

func TestMaybeAutoCompressHardHintThenLocal(t *testing.T) {
	withContextConfig(t)
	sink := &recordingSink{}
	var newHistory []map[string]any
	messages := []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": strings.Repeat("question ", 1000)},
	}
	state := &hardState{}
	updated, action := maybeAutoCompress(sink, messages, &Usage{PromptTokens: 600_000, CompletionTokens: 1}, "", "", &newHistory, nil, state, true)
	if action != "reminded" || !state.Reminded {
		t.Fatalf("首次硬水位应注入提醒：action=%q state=%+v", action, state)
	}
	lastMsg := updated[len(updated)-1]
	if content, _ := lastMsg["content"].(string); !strings.Contains(content, "<context_hard_watermark>") {
		t.Fatalf("应注入硬水位指令：%#v", lastMsg)
	}
	if len(newHistory) != 1 {
		t.Fatalf("early newHistory 应包含硬提示：%d", len(newHistory))
	}
	foundHardWarning := false
	for _, e := range sink.evts {
		if e["t"] == "warning" && e["code"] == "context_hard_watermark" {
			foundHardWarning = true
		}
	}
	if !foundHardWarning {
		t.Fatal("缺少 context_hard_watermark warning 事件")
	}
	// 已提醒过仍触发 → 本地摘要压缩，不生成摘要版本
	updated2, action2 := maybeAutoCompress(sink, updated, &Usage{PromptTokens: 600_000, CompletionTokens: 1}, "", "", &newHistory, nil, state, true)
	if action2 != "compressed" || state.Reminded {
		t.Fatalf("二次触发应本地压缩：action=%q state=%+v", action2, state)
	}
	foundAuto := false
	for _, e := range sink.evts {
		if e["t"] == "warning" && e["code"] == "context_auto_compressed" {
			foundAuto = true
		}
	}
	if !foundAuto {
		t.Fatal("缺少 context_auto_compressed warning 事件")
	}
	if len(updated2) == 0 || updated2[0]["role"] != "system" {
		t.Fatalf("压缩后 system 应保留：%#v", updated2)
	}
	var _ events.Sink = sink
}

func TestCompressMessagesDoesNotAppendHistoryToNewHistory(t *testing.T) {
	withContextConfig(t)
	sink := &recordingSink{}
	var newHistory []map[string]any
	messages := []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": "user", "content": "hi"},
		{"role": "assistant", "content": "yo"},
	}
	keep := 1
	msgs := rebuildMessages(messages, "summary body", RebuildOptions{KeepRecent: &keep, Reason: "manual"})
	if len(msgs) == 0 {
		t.Fatal("rebuild 结果为空")
	}
	out := compressMessages(sink, messages, "summary body", "manual",
		&ContextSnapshot{Used: 500_000, Limit: 1_000_000, Percent: 0.50},
		"", "", &newHistory, "manual", false)
	if len(newHistory) != 0 {
		t.Fatalf("压缩摘要不应写入 newHistory：%#v", newHistory)
	}
	if len(out) < 2 || out[1]["role"] != db.InsertUserRole {
		t.Fatalf("压缩后第二条应为 insert_user 摘要：%#v", out)
	}
	content, _ := out[1]["content"].(string)
	if !strings.HasPrefix(content, "<history>\n") || !strings.Contains(content, "summary body") {
		t.Fatalf("摘要消息格式不符：%q", content)
	}
}
