package llm

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"go-shell/internal/config"
	"go-shell/internal/db"
	"go-shell/internal/tools"
)

func toolCallFixture(id string) map[string]any {
	return map[string]any{
		"id":   id,
		"type": "function",
		"function": map[string]any{
			"name":      "execute_system_command",
			"arguments": "{}",
		},
	}
}

func warningCodes(sink *recordingSink) []string {
	var codes []string
	for _, e := range sink.evts {
		if t, _ := e["t"].(string); t != "warning" {
			continue
		}
		if code, _ := e["code"].(string); code != "" {
			codes = append(codes, code)
		}
	}
	return codes
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestFormatHistoryMessageWrapsPreambleAndSummary(t *testing.T) {
	out := formatHistoryMessage("SUM")
	if !strings.HasPrefix(out, "<history>\n") {
		t.Fatalf("缺少 <history> 前缀：%q", out)
	}
	if !strings.HasSuffix(out, "\n</history>") {
		t.Fatalf("缺少 </history> 后缀：%q", out)
	}
	if !strings.Contains(out, historyPreamble) {
		t.Fatalf("缺少 historyPreamble：%q", out)
	}
	if !strings.Contains(out, "SUM") {
		t.Fatalf("缺少摘要正文：%q", out)
	}
	if formatCompressedMessage("SUM") != out {
		t.Fatal("formatCompressedMessage 应复用 formatHistoryMessage")
	}
	if FormatHistoryMessage("SUM") != out {
		t.Fatal("FormatHistoryMessage 应与 formatHistoryMessage 一致")
	}
	for _, kw := range []string{"checkpoint", "todo", "不要复制待办正文"} {
		if !strings.Contains(historyPreamble, kw) {
			t.Fatalf("historyPreamble 缺少 %q：%q", kw, historyPreamble)
		}
	}
}

func TestFormatHistoryMessageEmptySummarySafe(t *testing.T) {
	out := formatHistoryMessage("")
	if !strings.HasPrefix(out, "<history>\n") || !strings.HasSuffix(out, "\n</history>") {
		t.Fatalf("空摘要包裹不符：%q", out)
	}
	if !strings.Contains(out, historyPreamble) {
		t.Fatalf("空摘要仍应包含 preamble：%q", out)
	}
}

func TestRebuildMessagesUsesHistoryFramework(t *testing.T) {
	withContextConfig(t)
	config.ContextKeepMessages = 4
	messages := []map[string]any{
		{"role": "system", "content": "SYS"},
		{"role": "user", "content": "CURRENT"},
	}
	out := rebuildMessages(messages, "REBUILD SUM", RebuildOptions{Reason: "manual"})
	var hist []map[string]any
	for _, m := range out {
		if role, _ := m["role"].(string); role == db.InsertUserRole {
			hist = append(hist, m)
		}
	}
	if len(hist) != 1 {
		t.Fatalf("摘要消息数=%d，期望 1：%#v", len(hist), out)
	}
	if got, _ := hist[0]["content"].(string); got != formatHistoryMessage("REBUILD SUM") {
		t.Fatalf("摘要消息格式不符：%q", got)
	}
}

func TestCompressionHintsContainContractAndKeepTags(t *testing.T) {
	withContextConfig(t)
	snap := ContextSnapshot{Used: 310_000, Limit: 1_000_000, Percent: 0.31}
	hint := buildContextHint(snap)
	for _, kw := range []string{"<context_budget>", "</context_budget>", "31.0%",
		"310,000 / 1,000,000 tokens", "关键决策", "关键结论", "文件路径",
		"约束与用户偏好", "关键数据", "合并", "不要复制待办正文"} {
		if !strings.Contains(hint, kw) {
			t.Fatalf("软提醒缺少 %q：%s", kw, hint)
		}
	}
	hard := buildHardHint(snap)
	for _, kw := range []string{"<context_hard_watermark>", "</context_hard_watermark>", "31.0%",
		"50.0%", "关键决策", "关键结论", "文件路径", "约束与用户偏好", "关键数据",
		"合并", "不要复制"} {
		if !strings.Contains(hard, kw) {
			t.Fatalf("硬水位提示缺少 %q：%s", kw, hard)
		}
	}
}

func TestCompressContextToolDescriptionContainsContract(t *testing.T) {
	var desc, contentDesc string
	for _, tool := range tools.ToolsSchema() {
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			continue
		}
		if name, _ := fn["name"].(string); name != "compress_context" {
			continue
		}
		desc, _ = fn["description"].(string)
		params, _ := fn["parameters"].(map[string]any)
		props, _ := params["properties"].(map[string]any)
		contentProp, _ := props["content"].(map[string]any)
		contentDesc, _ = contentProp["description"].(string)
	}
	if desc == "" || contentDesc == "" {
		t.Fatal("未找到 compress_context 工具描述")
	}
	for _, text := range []string{desc, contentDesc} {
		for _, kw := range []string{"关键决策", "关键数据"} {
			if !strings.Contains(text, kw) {
				t.Fatalf("工具描述缺少 %q：%q", kw, text)
			}
		}
	}
	if !strings.Contains(desc, "不要丢弃") {
		t.Fatalf("工具描述缺少「不要丢弃」：%q", desc)
	}
	if !strings.Contains(contentDesc, "不要复制待办正文") {
		t.Fatalf("content 描述缺少「不要复制待办正文」：%q", contentDesc)
	}
}

func TestContextEnvExampleDocumentsNewSettings(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		"CONTEXT_KEEP_TOOL_TAIL_CHARS=800",
		"CONTEXT_PRUNE_TOOL_ON_HARD=true",
		"CONTEXT_LOCAL_COMPRESS_MAX_RETRIES=1",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf(".env.example 缺少 %q", want)
		}
	}
}

func TestTruncateToolTextKeepsHeadAndTailAndIsIdempotent(t *testing.T) {
	withContextConfig(t)
	config.ContextKeepToolTailChars = 60
	text := "HEAD_MARKER" + strings.Repeat("x", 5000) + "TAIL_ERROR"
	out := truncateToolText(text, 300)
	if utf8.RuneCountInString(out) > 300 {
		t.Fatalf("截断结果 rune 数超限：%d", utf8.RuneCountInString(out))
	}
	if !strings.HasPrefix(out, "HEAD_MARKER") {
		t.Fatalf("应保留头部：%q", out)
	}
	if !strings.HasSuffix(out, "TAIL_ERROR") {
		t.Fatalf("应保留尾部：%q", out)
	}
	if !strings.Contains(out, "已截断") || !strings.Contains(out, strconv.Itoa(utf8.RuneCountInString(text))) {
		t.Fatalf("缺少截断标记或原字符数：%q", out)
	}
	if again := truncateToolText(out, 300); again != out {
		t.Fatal("截断应幂等")
	}
}

func TestTruncateToolTextTinyBudgetNeverExceeds(t *testing.T) {
	withContextConfig(t)
	text := strings.Repeat("A", 1000)
	for _, maxChars := range []int{1, 5, 10, 40} {
		out := truncateToolTextTail(text, maxChars, 20)
		if utf8.RuneCountInString(out) > maxChars {
			t.Fatalf("max=%d 时结果超限：%q", maxChars, out)
		}
	}
	zh := strings.Repeat("中文", 100)
	out := truncateToolTextTail(zh, 40, 10)
	if utf8.RuneCountInString(out) > 40 {
		t.Fatalf("多字节文本 rune 数超限：%d", utf8.RuneCountInString(out))
	}
}

func TestRebuildMessagesKeepsToolTailError(t *testing.T) {
	withContextConfig(t)
	config.ContextKeepMessages = 2
	config.ContextKeepToolChars = 300
	config.ContextKeepToolTailChars = 60
	huge := "LOG" + strings.Repeat("y", 10000) + "TAIL_ERROR"
	messages := []map[string]any{
		{"role": "system", "content": "SYS"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{toolCallFixture("c1")}},
		{"role": "tool", "tool_call_id": "c1", "content": huge},
		{"role": "user", "content": "CURRENT"},
	}
	out := rebuildMessages(messages, "SUMMARY", RebuildOptions{Reason: "manual"})
	var toolMsgs []map[string]any
	for _, m := range out {
		if role, _ := m["role"].(string); role == "tool" {
			toolMsgs = append(toolMsgs, m)
		}
	}
	if len(toolMsgs) != 1 {
		t.Fatalf("tool 消息数=%d，期望 1", len(toolMsgs))
	}
	content, _ := toolMsgs[0]["content"].(string)
	if utf8.RuneCountInString(content) > 300 {
		t.Fatalf("tool 结果 rune 数超限：%d", utf8.RuneCountInString(content))
	}
	if !strings.HasSuffix(content, "TAIL_ERROR") {
		t.Fatalf("应保留工具尾部报错：%q", content)
	}
}

func TestPruneToolResultsOnlyLongToolStringsAndNotTodo(t *testing.T) {
	withContextConfig(t)
	config.ContextKeepToolTailChars = 40
	longTodoJSON := `{"status":"ok","result":{"kind":"todo","items":["` +
		strings.Repeat("T", 600) + `"]}}`
	longTodoBlock := `<todo version="1">` + strings.Repeat("待办", 300) + `</todo>`
	msgs := []map[string]any{
		{"role": "tool", "tool_call_id": "c1", "content": "HEAD" + strings.Repeat("x", 1000) + "TAIL"},
		{"role": "tool", "tool_call_id": "c2", "content": longTodoJSON},
		{"role": "tool", "tool_call_id": "c3", "content": longTodoBlock},
		{"role": db.InsertUserRole, "content": longTodoBlock},
		{"role": "tool", "tool_call_id": "c4", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 1000)}}},
		{"role": "tool", "tool_call_id": "c5", "content": "short"},
		{"role": "tool", "tool_call_id": "c6", "content": "HEAD2" + strings.Repeat("z", 1000) + "TAIL2"},
	}
	origFirst := msgs[0]
	origLast := msgs[len(msgs)-1]
	changed := pruneToolResults(msgs, 200, nil)
	if changed != 2 {
		t.Fatalf("改写条数=%d，期望 2", changed)
	}
	first, _ := msgs[0]["content"].(string)
	if utf8.RuneCountInString(first) > 200 {
		t.Fatalf("裁剪后 rune 数超限：%d", utf8.RuneCountInString(first))
	}
	if !strings.Contains(first, "已截断") || !strings.HasSuffix(first, "TAIL") {
		t.Fatalf("裁剪结果不符：%q", first)
	}
	if origContent, _ := origFirst["content"].(string); len([]rune(origContent)) <= 1000 {
		t.Fatal("原 map 不应被就地修改")
	}
	if origContent, _ := origLast["content"].(string); len([]rune(origContent)) <= 1000 {
		t.Fatal("尾部原 map 不应被就地修改")
	}
	if got, _ := msgs[1]["content"].(string); got != longTodoJSON {
		t.Fatal("todo JSON 工具结果不应被裁剪")
	}
	if got, _ := msgs[2]["content"].(string); got != longTodoBlock {
		t.Fatal("<todo> 工具结果不应被裁剪")
	}
	if got, _ := msgs[3]["content"].(string); got != longTodoBlock {
		t.Fatal("insert_user todo 块不应被裁剪")
	}
	if _, ok := msgs[4]["content"].([]any); !ok {
		t.Fatal("非 string content 不应被改写")
	}
	if got, _ := msgs[5]["content"].(string); got != "short" {
		t.Fatal("短工具结果不应被改写")
	}
	if again := pruneToolResults(msgs, 200, nil); again != 0 {
		t.Fatalf("二次裁剪应返回 0，实际 %d", again)
	}
	// 继续验证 todo 前缀识别与显式 tailChars 参数
	tail := 10
	extra := []map[string]any{{"role": "tool", "tool_call_id": "c7", "content": "<todo version=\"2\">" + strings.Repeat("X", 500) + "</todo>"}}
	if n := pruneToolResults(extra, 100, &tail); n != 0 {
		t.Fatalf("todo 前缀结果不应被裁剪：%d", n)
	}
}

func TestMaybeAutoCompressPrunesAndReturnsPruned(t *testing.T) {
	withContextConfig(t)
	config.ContextWindowTokens = 2000
	config.ContextHardPercent = 0.50
	config.ContextPruneToolOnHard = true
	config.ContextKeepToolChars = 200
	config.ContextKeepToolTailChars = 60
	content := "HEAD" + strings.Repeat("A", 4000) + "TAIL_ERROR"
	messages := []map[string]any{
		{"role": "system", "content": "SYS"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{toolCallFixture("c1")}},
		{"role": "tool", "tool_call_id": "c1", "content": content},
	}
	sink := &recordingSink{}
	state := &hardState{}
	var newHistory []map[string]any
	updated, action := maybeAutoCompress(sink, messages, nil, "", "", &newHistory, nil, state, true)
	if action != "pruned" {
		t.Fatalf("期望 pruned，实际 %q", action)
	}
	if state.Reminded {
		t.Fatal("pruned 不应修改 reminded")
	}
	codes := warningCodes(sink)
	if !containsString(codes, "context_pruned") {
		t.Fatalf("缺少 context_pruned 告警：%v", codes)
	}
	if containsString(codes, "context_auto_compressed") {
		t.Fatalf("pruned 不应触发本地压缩：%v", codes)
	}
	for _, m := range updated {
		if text := contentText(m); strings.Contains(text, "<context_hard_watermark>") ||
			strings.Contains(text, "<context_budget>") {
			t.Fatalf("pruned 不应注入提醒：%q", text)
		}
	}
	if len(newHistory) != 0 {
		t.Fatalf("pruned 不应写入 newHistory：%d", len(newHistory))
	}
	toolText, _ := updated[2]["content"].(string)
	if utf8.RuneCountInString(toolText) > 200 || !strings.HasSuffix(toolText, "TAIL_ERROR") {
		t.Fatalf("工具结果未按预期裁剪：%q", toolText)
	}
}

func TestMaybeAutoCompressStillHardRemindsAfterPrune(t *testing.T) {
	withContextConfig(t)
	config.ContextWindowTokens = 2000
	config.ContextHardPercent = 0.50
	config.ContextPruneToolOnHard = true
	config.ContextKeepToolChars = 200
	config.ContextKeepToolTailChars = 60
	content := "HEAD" + strings.Repeat("A", 4000) + "TAIL_ERROR"
	messages := []map[string]any{
		{"role": "system", "content": "SYS"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{toolCallFixture("c1")}},
		{"role": "tool", "tool_call_id": "c1", "content": content},
		{"role": "user", "content": strings.Repeat("U", 4000)},
	}
	sink := &recordingSink{}
	state := &hardState{}
	var newHistory []map[string]any
	updated, action := maybeAutoCompress(sink, messages, nil, "", "", &newHistory, nil, state, true)
	if action != "reminded" || !state.Reminded {
		t.Fatalf("裁剪后仍超硬水位应提醒：action=%q state=%+v", action, state)
	}
	codes := warningCodes(sink)
	if !containsString(codes, "context_pruned") || !containsString(codes, "context_hard_watermark") {
		t.Fatalf("告警事件不符：%v", codes)
	}
	last := updated[len(updated)-1]
	if text := contentText(last); !strings.Contains(text, "<context_hard_watermark>") {
		t.Fatalf("缺少硬水位提醒：%q", text)
	}
}

func TestMaybeAutoCompressPruneSwitchOffSkipsPruning(t *testing.T) {
	withContextConfig(t)
	config.ContextWindowTokens = 2000
	config.ContextHardPercent = 0.50
	config.ContextPruneToolOnHard = false
	content := "HEAD" + strings.Repeat("A", 4000) + "TAIL_ERROR"
	messages := []map[string]any{
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{toolCallFixture("c1")}},
		{"role": "tool", "tool_call_id": "c1", "content": content},
	}
	sink := &recordingSink{}
	var newHistory []map[string]any
	_, action := maybeAutoCompress(sink, messages, nil, "", "", &newHistory, nil, &hardState{}, true)
	if action != "reminded" {
		t.Fatalf("关闭裁剪应直接提醒，实际 %q", action)
	}
	if got, _ := messages[1]["content"].(string); got != content {
		t.Fatal("关闭裁剪时工具结果不应被改动")
	}
	if containsString(warningCodes(sink), "context_pruned") {
		t.Fatal("关闭裁剪不应产生 context_pruned")
	}
}

func TestEstimateCompressionGainSigns(t *testing.T) {
	big := []map[string]any{{"role": "user", "content": strings.Repeat("x", 700)}}
	small := []map[string]any{{"role": "user", "content": "ok"}}
	if estimateCompressionGain(big, small) <= 0 {
		t.Fatal("压缩变小应为正")
	}
	if estimateCompressionGain(small, big) >= 0 {
		t.Fatal("压缩变大应为负")
	}
	if got := estimateCompressionGain(nil, nil); got != 0 {
		t.Fatalf("空切片差应为 0，实际 %d", got)
	}
}

func TestCompressMessagesNotSmallerWarnsButApplies(t *testing.T) {
	withContextConfig(t)
	config.ContextKeepMessages = 4
	messages := []map[string]any{
		{"role": "system", "content": "SYS"},
		{"role": "user", "content": "hi"},
	}
	sink := &recordingSink{}
	summary := strings.Repeat("S", 5000)
	out := compressMessages(sink, messages, summary, "auto",
		&ContextSnapshot{Used: 100, Limit: 1_000_000, Percent: 0.0001},
		"", "", nil, "local", false)
	if len(out) == 0 {
		t.Fatal("压缩后消息不应为空")
	}
	codes := warningCodes(sink)
	if !containsString(codes, "context_compress_not_smaller") {
		t.Fatalf("缺少收缩告警：%v", codes)
	}
	found := false
	for _, m := range out {
		if strings.Contains(contentText(m), strings.Repeat("S", 100)) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("即使未变小也应保留摘要生效")
	}
}

func TestLocalCompressCapOnePerState(t *testing.T) {
	withContextConfig(t)
	config.ContextLocalCompressMaxRetries = 1
	messages := []map[string]any{
		{"role": "system", "content": "SYS"},
		{"role": "user", "content": "hello"},
	}
	sink := &recordingSink{}
	state := &hardState{Reminded: true}
	usage := &Usage{PromptTokens: 600_000, CompletionTokens: 1000}
	var newHistory []map[string]any
	updated, first := maybeAutoCompress(sink, messages, usage, "", "", &newHistory, nil, state, false)
	if first != "compressed" {
		t.Fatalf("首次本地兜底应压缩，实际 %q", first)
	}
	if state.LocalCompressCount != 1 || state.Reminded {
		t.Fatalf("压缩后状态不符：%+v", state)
	}
	_, second := maybeAutoCompress(sink, updated, usage, "", "", &newHistory, nil, state, false)
	if second != "" {
		t.Fatalf("第二次应被上限跳过，实际 %q", second)
	}
	if state.LocalCompressCount != 1 {
		t.Fatalf("上限后计数不应增加：%d", state.LocalCompressCount)
	}
	codes := warningCodes(sink)
	if !containsString(codes, "context_auto_compress_capped") {
		t.Fatalf("缺少兜底上限告警：%v", codes)
	}
	compressedCount := 0
	for _, code := range codes {
		if code == "context_auto_compressed" {
			compressedCount++
		}
	}
	if compressedCount != 1 {
		t.Fatalf("本地压缩事件数=%d，期望 1", compressedCount)
	}
}

func TestLocalCompressZeroLimitMeansUnlimited(t *testing.T) {
	withContextConfig(t)
	config.ContextLocalCompressMaxRetries = 0
	messages := []map[string]any{
		{"role": "system", "content": "SYS"},
		{"role": "user", "content": "hello"},
	}
	sink := &recordingSink{}
	state := &hardState{Reminded: true}
	usage := &Usage{PromptTokens: 600_000, CompletionTokens: 1000}
	var newHistory []map[string]any
	updated1, first := maybeAutoCompress(sink, messages, usage, "", "", &newHistory, nil, state, false)
	if first != "compressed" {
		t.Fatalf("首次应压缩，实际 %q", first)
	}
	_, second := maybeAutoCompress(sink, updated1, usage, "", "", &newHistory, nil, state, false)
	if second != "compressed" {
		t.Fatalf("0=不限时第二次也应压缩，实际 %q", second)
	}
	if state.LocalCompressCount != 2 {
		t.Fatalf("计数=%d，期望 2", state.LocalCompressCount)
	}
	if containsString(warningCodes(sink), "context_auto_compress_capped") {
		t.Fatal("不限次数不应出现上限告警")
	}
}
