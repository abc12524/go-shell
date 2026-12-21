package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go-shell/internal/config"
	"go-shell/internal/db"
	"go-shell/internal/events"
)

// ContextSnapshot 当前上下文窗口占用快照。
type ContextSnapshot struct {
	Used    int64
	Limit   int64
	Percent float64
}

const (
	contextHintTag  = "context_budget"
	hardHintTag     = "context_hard_watermark"
	autoCompressTag = "context_auto_compressed"
)

var contextHintPctRe = regexp.MustCompile(`(?s)<` + contextHintTag + `>.*?([0-9]+(?:\.[0-9]+)?)%`)

func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// estimateTokens 粗略 token 估算：中英文混合按 3.5 字符/token 保守估计。
func estimateTokens(text string) int64 {
	n := utf8.RuneCountInString(text)
	if n <= 0 {
		return 1
	}
	return int64(float64(n)/3.5) + 1
}

// estimateMessagesTokens 估算一批尚未纳入 API usage 的消息。
func estimateMessagesTokens(msgs []map[string]any) int64 {
	var total int64
	for _, m := range msgs {
		b, err := marshalJSON(m)
		if err != nil {
			total += estimateTokens(fmt.Sprint(m))
			continue
		}
		total += estimateTokens(string(b))
	}
	return total
}

func contextSnapshotLimit(promptTokens, completionTokens, extraTokens, limit int64) ContextSnapshot {
	if limit <= 0 {
		limit = int64(config.ContextWindowTokens)
	}
	if limit <= 0 {
		limit = 1_000_000
	}
	used := promptTokens + completionTokens + extraTokens
	if used < 0 {
		used = 0
	}
	return ContextSnapshot{Used: used, Limit: limit, Percent: float64(used) / float64(limit)}
}

func contextSnapshot(promptTokens, completionTokens, extraTokens int64) ContextSnapshot {
	return contextSnapshotLimit(promptTokens, completionTokens, extraTokens, 0)
}

// snapshotForContext 计算当前上下文快照。
// 有 API usage 时以 usage（prompt+completion）为基线，再加尚未进入 usage 的新增消息估算；
// 没有 usage（首次请求前）时直接估算整批 messages。
func snapshotForContext(messages []map[string]any, usage *Usage, extraMessages []map[string]any) ContextSnapshot {
	extraTokens := estimateMessagesTokens(extraMessages)
	if usage != nil {
		return contextSnapshotLimit(usage.PromptTokens, usage.CompletionTokens, extraTokens, 0)
	}
	total := estimateMessagesTokens(messages) + extraTokens
	return contextSnapshotLimit(0, 0, total, 0)
}

func formatTokens(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func lastHintPercent(messages []map[string]any) (float64, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		content := contentText(messages[i])
		if !strings.Contains(content, "<"+contextHintTag+">") {
			continue
		}
		m := contextHintPctRe.FindStringSubmatch(content)
		if len(m) == 2 {
			var pct float64
			if _, err := fmt.Sscanf(m[1], "%f", &pct); err == nil {
				return pct / 100, true
			}
		}
	}
	return 0, false
}

func contextHintDue(messages []map[string]any, snap ContextSnapshot) bool {
	threshold := config.ContextCompactThreshold
	if threshold <= 0 || snap.Percent < threshold {
		return false
	}
	last, ok := lastHintPercent(messages)
	if !ok {
		return true
	}
	return snap.Percent+1e-9 >= last+config.ContextCompactRepeatStep
}

// hardDue 是否已到硬水位：默认 0.50（CONTEXT_HARD_PERCENT），达到即强制压缩。
func hardDue(snap ContextSnapshot) bool {
	if !config.ContextAutoCompress {
		return false
	}
	hard := config.ContextHardPercent
	if hard <= 0 || hard > 1 {
		return false
	}
	return snap.Percent+1e-9 >= hard
}

// buildContextHint 生成软压缩提醒（insert_user）。
func buildContextHint(snap ContextSnapshot) string {
	return fmt.Sprintf("<system-reminder>\n<%s>\n"+
		"上下文已占用模型窗口约 %.1f%%（%s / %s tokens），已达到 %.0f%% 压缩水位。\n"+
		"请优先调用 compress_context 把当前工作整理成交接文档；"+
		"写摘要前先核对 todo 是否与当前进度一致，摘要需包含已完成工作与关键决策、"+
		"关键结论 / 文件路径 / 约束与用户偏好、未完成或下一步（只指向最新 "+
		"<todo version=N>，不要复制待办正文）、关键数据 / 示例 / 引用；"+
		"若上下文已有旧 <history> 摘要，应合并仍为真的事实，不要丢弃；"+
		"摘要只写背景、结论与注意事项，不要复制待办正文（todo 不随摘要压缩或改写）；"+
		"压缩完成前不要再发起新的探索性工具调用。\n"+
		"</%s>\n</system-reminder>",
		contextHintTag, snap.Percent*100, formatTokens(snap.Used), formatTokens(snap.Limit),
		config.ContextCompactThreshold*100, contextHintTag)
}

// buildHardHint 硬水位触发时注入主对话的压缩指令（insert_user），不另起模型请求。
func buildHardHint(snap ContextSnapshot) string {
	hard := config.ContextHardPercent
	if hard <= 0 {
		hard = 0.50
	}
	return fmt.Sprintf("<system-reminder>\n<%s>\n"+
		"上下文已占用模型窗口约 %.1f%%（%s / %s tokens），已达到 %.0f%% 硬水位。\n"+
		"请先核对线程 todo（该取消的标为 cancelled、已完成的标为 done），"+
		"再立即调用 compress_context 把当前工作整理成交接文档："+
		"摘要需包含已完成工作与关键决策、关键结论 / 文件路径 / 约束与用户偏好、"+
		"未完成或下一步（只指向最新 <todo version=N>，不要复制待办正文）、"+
		"关键数据 / 示例 / 引用；若上下文已有旧 <history> 摘要，应合并仍为真的事实，"+
		"不要丢弃；摘要只写背景、结论与注意事项，不要复制 todo 待办正文"+
		"（待办留在 todo 中独立维护），然后继续完成用户任务；"+
		"压缩完成前不要发起新的探索性工具调用。\n"+
		"</%s>\n</system-reminder>",
		hardHintTag, snap.Percent*100, formatTokens(snap.Used), formatTokens(snap.Limit),
		hard*100, hardHintTag)
}

// setContextMetrics 把最近一次请求的窗口水位挂到累计 usage 上，供末尾展示。
func setContextMetrics(total, usage *Usage) *Usage {
	if total == nil || usage == nil {
		return total
	}
	snap := contextSnapshot(usage.PromptTokens, usage.CompletionTokens, 0)
	total.ContextUsedTokens = snap.Used
	total.ContextWindowTokens = snap.Limit
	total.ContextPercent = snap.Percent
	return total
}

// maybeContextHint 达到水位时追加一条 insert_user 压缩提醒；同一水位带只提醒一次。
func maybeContextHint(sink events.Sink, messages []map[string]any, usage *Usage,
	sessionID, ovSessionID string, newHistory *[]map[string]any, extraMessages []map[string]any) []map[string]any {
	if usage == nil || config.ContextCompactThreshold <= 0 {
		return messages
	}
	snap := contextSnapshotLimit(usage.PromptTokens, usage.CompletionTokens,
		estimateMessagesTokens(extraMessages), 0)
	if !contextHintDue(messages, snap) {
		return messages
	}
	hintMsg := map[string]any{"role": db.InsertUserRole, "content": buildContextHint(snap)}
	messages = append(messages, hintMsg)
	if newHistory != nil {
		*newHistory = append(*newHistory, hintMsg)
	}
	persist(sessionID, ovSessionID, []map[string]any{hintMsg})
	events.Warning(sink, fmt.Sprintf("上下文约 %.1f%%（%s/%s tokens），已提示模型调用 compress_context",
		snap.Percent*100, formatTokens(snap.Used), formatTokens(snap.Limit)), "context_compact_hint")
	return messages
}

// ===== 本地摘要 / 压缩重建 =====

func truthyAny(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	default:
		return true
	}
}

func contentText(msg map[string]any) string {
	if msg == nil {
		return ""
	}
	content, ok := msg["content"]
	if !ok || content == nil {
		return ""
	}
	if s, ok := content.(string); ok {
		return s
	}
	b, err := marshalJSON(content)
	if err != nil {
		return fmt.Sprint(content)
	}
	return string(b)
}

func clipText(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return strings.TrimRightFunc(string(runes[:limit]), unicode.IsSpace) + "…"
}

func flattenNewlines(s string) string {
	return strings.ReplaceAll(s, "\n", " ")
}

// isTodoBlockMessage 是否是 <todo version=...> 块消息（不进入本地摘要，压缩重建时丢弃）。
func isTodoBlockMessage(msg map[string]any) bool {
	if msg == nil {
		return false
	}
	role, _ := msg["role"].(string)
	content, _ := msg["content"].(string)
	if role == db.InsertUserRole && strings.HasPrefix(content, "<todo version=") {
		return true
	}
	if v, ok := msg["_attach"].(string); ok && v == "todo" {
		return true
	}
	return false
}

// IsTodoBlockMessage 兼容外部识别 todo 注入块。
func IsTodoBlockMessage(msg map[string]any) bool { return isTodoBlockMessage(msg) }

func isAnyAttachMessage(msg map[string]any) bool {
	if msg == nil {
		return false
	}
	return truthyAny(msg["_attach"])
}

func toolCallsOf(msg map[string]any) []map[string]any {
	if msg == nil {
		return nil
	}
	switch list := msg["tool_calls"].(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, it := range list {
			if m, ok := it.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func toolCallNames(messages []map[string]any) map[string]string {
	names := map[string]string{}
	for _, m := range messages {
		if role, _ := m["role"].(string); role != "assistant" {
			continue
		}
		for _, tc := range toolCallsOf(m) {
			cid := stringOf(tc["id"])
			if cid == "" {
				continue
			}
			fn, _ := tc["function"].(map[string]any)
			name := ""
			if fn != nil {
				name = stringOf(fn["name"])
			}
			if name == "" {
				name = "tool"
			}
			names[cid] = name
		}
	}
	return names
}

func toolCallActions(messages []map[string]any) map[string]string {
	actions := map[string]string{}
	for _, m := range messages {
		if role, _ := m["role"].(string); role != "assistant" {
			continue
		}
		for _, tc := range toolCallsOf(m) {
			cid := stringOf(tc["id"])
			if cid == "" {
				continue
			}
			fn, _ := tc["function"].(map[string]any)
			if fn == nil || stringOf(fn["name"]) != "work_state" {
				continue
			}
			raw := fn["arguments"]
			var args map[string]any
			switch v := raw.(type) {
			case string:
				_ = json.Unmarshal([]byte(v), &args)
			case map[string]any:
				args = v
			}
			if args != nil {
				actions[cid] = stringOf(args["action"])
			}
		}
	}
	return actions
}

func isTodoToolContent(content any) bool {
	raw := strings.TrimLeftFunc(contentText(map[string]any{"content": content}), unicode.IsSpace)
	if strings.HasPrefix(raw, "<todo") || strings.Contains(raw, "<todo version=") {
		return true
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return false
	}
	result, _ := env["result"].(map[string]any)
	if result == nil {
		return false
	}
	kind, _ := result["kind"].(string)
	return kind == "todo"
}

// buildLocalSummary 确定性本地摘要：不依赖模型，保留最近请求、进展与关键工具结果摘要。
func buildLocalSummary(messages []map[string]any, snap *ContextSnapshot) string {
	return buildLocalSummaryMax(messages, snap, 8000)
}

func buildLocalSummaryMax(messages []map[string]any, snap *ContextSnapshot, maxChars int) string {
	lines := []string{"## 自动上下文压缩摘要"}
	if snap != nil {
		lines = append(lines, fmt.Sprintf("- 触发水位：%.1f%%（约 %d / %d tokens），原消息数 %d",
			snap.Percent*100, snap.Used, snap.Limit, len(messages)))
	} else {
		lines = append(lines, fmt.Sprintf("- 原消息数：%d", len(messages)))
	}

	previous := ""
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m == nil || isAnyAttachMessage(m) || isTodoBlockMessage(m) {
			continue
		}
		text := contentText(m)
		if strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "<todo") {
			continue
		}
		if strings.Contains(text, "<history>") || strings.Contains(text, "<"+autoCompressTag+">") {
			previous = clipText(text, 2000)
			break
		}
	}
	if previous != "" {
		lines = append(lines, "\n### 已有交接摘要（节选）", previous)
	}

	var users []string
	for i := len(messages) - 1; i >= 0 && len(users) < 4; i-- {
		m := messages[i]
		if m == nil || isAnyAttachMessage(m) || isTodoBlockMessage(m) {
			continue
		}
		if role, _ := m["role"].(string); role != "user" {
			continue
		}
		text := contentText(m)
		lstrip := strings.TrimLeftFunc(text, unicode.IsSpace)
		if strings.TrimSpace(text) == "" || strings.HasPrefix(lstrip, "<todo") {
			continue
		}
		if strings.Contains(text, "<todo version=") {
			continue
		}
		if strings.HasPrefix(lstrip, "<history") {
			continue
		}
		users = append(users, clipText(text, 500))
	}
	if len(users) > 0 {
		lines = append(lines, "\n### 最近用户请求")
		for i := len(users) - 1; i >= 0; i-- {
			idx := len(users) - i
			lines = append(lines, fmt.Sprintf("%d. %s", idx, flattenNewlines(users[i])))
		}
	}

	names := toolCallNames(messages)
	actions := toolCallActions(messages)
	type toolSnippet struct{ name, body string }
	var tools []toolSnippet
	for i := len(messages) - 1; i >= 0 && len(tools) < 6; i-- {
		m := messages[i]
		if m == nil {
			continue
		}
		if role, _ := m["role"].(string); role != "tool" {
			continue
		}
		cid := stringOf(m["tool_call_id"])
		name := names[cid]
		if name == "" {
			name = "tool"
		}
		action := actions[cid]
		body := contentText(m)
		if isTodoToolContent(body) {
			continue
		}
		if name == "work_state" && (action == "todo_list" || action == "todo_add" || action == "todo_update") {
			continue
		}
		tools = append(tools, toolSnippet{name: name, body: clipText(body, 400)})
	}
	if len(tools) > 0 {
		lines = append(lines, "\n### 关键工具结果摘要")
		for i := len(tools) - 1; i >= 0; i-- {
			lines = append(lines, fmt.Sprintf("- `%s`: %s", tools[i].name, flattenNewlines(tools[i].body)))
		}
	}

	var assistants []string
	for i := len(messages) - 1; i >= 0 && len(assistants) < 3; i-- {
		m := messages[i]
		if m == nil {
			continue
		}
		if role, _ := m["role"].(string); role != "assistant" {
			continue
		}
		if len(toolCallsOf(m)) > 0 {
			continue
		}
		text := contentText(m)
		if strings.TrimSpace(text) == "" {
			continue
		}
		assistants = append(assistants, clipText(text, 500))
	}
	if len(assistants) > 0 {
		lines = append(lines, "\n### 最近助手进展")
		for i := len(assistants) - 1; i >= 0; i-- {
			lines = append(lines, "- "+flattenNewlines(assistants[i]))
		}
	}
	lines = append(lines, "\n（以上为系统自动生成的上下文摘要，继续基于它完成当前任务。）")
	return clipText(strings.Join(lines, "\n"), maxChars)
}

const historyPreamble = "以下为系统自动生成的上下文交接摘要（checkpoint），用于释放上下文空间：" +
	"请把它当作已确立的背景，直接基于它和后续消息继续任务，不要复述或确认本摘要。" +
	"未完成待办保存在独立的 〈todo version=N〉 块中（以版本号最大的最新块为准），" +
	"压缩不会改写或合并 todo；本摘要不要复制待办正文，只保留背景、已完成工作、" +
	"关键决策/结论/文件路径/约束与注意事项、未完成方向与关键数据引用，" +
	"若已有旧摘要应合并仍为真的事实。"

func formatHistoryMessage(summaryText string) string {
	return "<history>\n" + historyPreamble + "\n" + strings.TrimSpace(summaryText) + "\n</history>"
}

// FormatHistoryMessage 生成固定 <history> 框架的摘要消息内容（供 chat 等包复用）。
func FormatHistoryMessage(summaryText string) string {
	return formatHistoryMessage(summaryText)
}

// formatCompressedMessage 生成替换进内存 messages 的压缩摘要消息内容（insert_user，独立 <history> 块）。
func formatCompressedMessage(summaryText string) string {
	return formatHistoryMessage(summaryText)
}

type messageUnit []map[string]any

// messageUnits 把消息切成不可拆分的单元：assistant(tool_calls) + 紧随其后的 tool 结果为一组。
func messageUnits(messages []map[string]any) []messageUnit {
	var units []messageUnit
	i := 0
	n := len(messages)
	for i < n {
		m := messages[i]
		if m == nil {
			units = append(units, messageUnit{m})
			i++
			continue
		}
		role, _ := m["role"].(string)
		if role == "assistant" && len(toolCallsOf(m)) > 0 {
			unit := messageUnit{m}
			j := i + 1
			for j < n && messages[j] != nil {
				if r, _ := messages[j]["role"].(string); r != "tool" {
					break
				}
				unit = append(unit, messages[j])
				j++
			}
			units = append(units, unit)
			i = j
			continue
		}
		if role == "tool" {
			i++
			continue
		}
		units = append(units, messageUnit{m})
		i++
	}
	return units
}

func truncateToolText(text string, maxChars int) string {
	return truncateToolTextTail(text, maxChars, config.ContextKeepToolTailChars)
}

func truncateToolTextTail(text string, maxChars int, tailChars int) string {
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}
	if tailChars < 0 {
		tailChars = 0
	}
	marker := fmt.Sprintf("\n…（上下文压缩：工具结果已截断，原 %d 字符，保留头尾）\n", len(runes))
	markerRunes := utf8.RuneCountInString(marker)
	if maxChars <= markerRunes+2 {
		if maxChars <= 0 {
			return ""
		}
		return string(runes[:maxChars])
	}
	avail := maxChars - markerRunes
	tail := tailChars
	if tail > avail/2 {
		tail = avail / 2
	}
	head := avail - tail
	if head < 1 {
		head = 1
		tail = avail - head
	}
	if tail > 0 {
		return string(runes[:head]) + marker + string(runes[len(runes)-tail:])
	}
	return string(runes[:head]) + marker
}

// pruneToolResults 硬水位前确定性裁剪超长工具结果：只改超长 tool str，跳过 todo/非 str。
// 返回被改写的工具消息数量；不修改原 map，用新 map 替换列表元素。
func pruneToolResults(messages []map[string]any, maxChars int, tailChars *int) int {
	if maxChars <= 0 {
		maxChars = config.ContextKeepToolChars
	}
	tail := config.ContextKeepToolTailChars
	if tailChars != nil {
		tail = *tailChars
	}
	changed := 0
	for i, m := range messages {
		if m == nil {
			continue
		}
		if role, _ := m["role"].(string); role != "tool" {
			continue
		}
		content, ok := m["content"].(string)
		if !ok || utf8.RuneCountInString(content) <= maxChars {
			continue
		}
		if isTodoToolContent(content) {
			continue
		}
		newContent := truncateToolTextTail(content, maxChars, tail)
		if newContent == content {
			continue
		}
		newMsg := copyMsg(m)
		newMsg["content"] = newContent
		messages[i] = newMsg
		changed++
	}
	return changed
}

func estimateCompressionGain(before, after []map[string]any) int {
	return int(estimateMessagesTokens(before) - estimateMessagesTokens(after))
}

func copyMsg(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// RebuildOptions 压缩重建参数。
type RebuildOptions struct {
	KeepRecent    *int
	MaxToolChars  *int
	Reason        string
	Limit         int64
	ExtraMessages []map[string]any
}

// rebuildMessages 压缩重建 messages：system + 摘要 + 最近若干完整消息单元（不修改入参）。
func rebuildMessages(messages []map[string]any, summaryText string, opts RebuildOptions) []map[string]any {
	keepRecent := config.ContextKeepMessages
	if opts.KeepRecent != nil {
		keepRecent = *opts.KeepRecent
	}
	maxToolChars := config.ContextKeepToolChars
	if opts.MaxToolChars != nil {
		maxToolChars = *opts.MaxToolChars
	}
	filtered := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		if isAnyAttachMessage(m) || isTodoBlockMessage(m) {
			continue
		}
		filtered = append(filtered, m)
	}
	extraTokens := estimateMessagesTokens(opts.ExtraMessages)
	var systemMsgs []map[string]any
	var rest []map[string]any
	for _, m := range filtered {
		if m != nil {
			if role, _ := m["role"].(string); role == "system" {
				systemMsgs = append(systemMsgs, copyMsg(m))
				continue
			}
		}
		rest = append(rest, m)
	}
	units := messageUnits(rest)
	var keepUnits []messageUnit
	if keepRecent > 0 && len(units) > 0 {
		start := len(units) - keepRecent
		if start < 0 {
			start = 0
		}
		keepUnits = append([]messageUnit{}, units[start:]...)
	}
	summary := strings.TrimSpace(summaryText)

	assemble := func(tail []messageUnit, text string) []map[string]any {
		out := make([]map[string]any, 0, len(systemMsgs)+1+len(tail))
		for _, m := range systemMsgs {
			out = append(out, copyMsg(m))
		}
		out = append(out, map[string]any{
			"role":    db.InsertUserRole,
			"content": formatCompressedMessage(text),
		})
		for _, unit := range tail {
			for _, m := range unit {
				if m == nil {
					out = append(out, nil)
					continue
				}
				c := copyMsg(m)
				if role, _ := c["role"].(string); role == "tool" {
					if txt, ok := c["content"].(string); ok {
						c["content"] = truncateToolText(txt, maxToolChars)
					}
				}
				out = append(out, c)
			}
		}
		return out
	}

	newMsgs := assemble(keepUnits, summary)
	limit := opts.Limit
	if limit <= 0 {
		limit = int64(config.ContextWindowTokens)
	}
	hard := config.ContextHardPercent
	var target int64
	if limit > 0 && hard > 0 {
		target = int64(float64(limit) * hard * 0.8)
	}
	if target > 0 {
		for len(keepUnits) > 0 && estimateMessagesTokens(newMsgs)+extraTokens > target {
			keepUnits = keepUnits[1:]
			newMsgs = assemble(keepUnits, summary)
		}
		if estimateMessagesTokens(newMsgs)+extraTokens > target {
			other := estimateMessagesTokens(systemMsgs) + extraTokens
			for _, unit := range keepUnits {
				other += estimateMessagesTokens(unit)
			}
			remaining := target - other
			if remaining > 20 {
				maxSummaryChars := int(float64(remaining)*3.5) - 160
				if maxSummaryChars < 120 {
					maxSummaryChars = 120
				}
				runes := []rune(summary)
				if len(runes) > maxSummaryChars {
					summary = strings.TrimRightFunc(string(runes[:maxSummaryChars]), unicode.IsSpace) +
						"\n…（摘要已截断）"
					newMsgs = assemble(keepUnits, summary)
				}
			}
		}
	}
	return newMsgs
}
