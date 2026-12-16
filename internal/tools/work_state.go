package tools

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go-shell/internal/config"
	"go-shell/internal/db"
	"go-shell/internal/envelope"
	"go-shell/internal/events"
)

var todoActions = []string{"todo_list", "todo_add", "todo_update", "summary_get", "summary_edit"}

func valueStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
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
		return fmt.Sprint(x)
	}
}

func parseIntAny(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if x != float64(int64(x)) {
			return 0, false
		}
		return int(x), true
	case int:
		return x, true
	case int64:
		return int(x), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func optionalBaseVersion(args map[string]any) (*int, string) {
	raw, ok := args["base_version"]
	if !ok || raw == nil {
		return nil, ""
	}
	if s, isStr := raw.(string); isStr && strings.TrimSpace(s) == "" {
		return nil, "base_version 必须是整数"
	}
	n, ok := parseIntAny(raw)
	if !ok {
		return nil, "base_version 必须是整数"
	}
	return &n, ""
}

func changedNumbers(v any) []int {
	var changes []map[string]any
	switch list := v.(type) {
	case []map[string]any:
		changes = list
	case []any:
		for _, raw := range list {
			if ch, ok := raw.(map[string]any); ok {
				changes = append(changes, ch)
			}
		}
	default:
		return []int{}
	}
	nums := make([]int, 0, len(changes))
	for _, ch := range changes {
		if ch == nil {
			continue
		}
		if n, ok := ch["number"]; ok && n != nil {
			if i, ok := parseIntAny(n); ok {
				nums = append(nums, i)
			}
		}
	}
	return nums
}

func parsePageArgs(args map[string]any) (int, int, string, string) {
	offset := 0
	if raw, ok := args["offset"]; ok && raw != nil && valueStr(raw) != "" {
		n, ok := parseIntAny(raw)
		if !ok {
			return 0, 0, "offset 必须是整数", "bad_request"
		}
		offset = n
	}
	if offset < 0 {
		return 0, 0, "offset 不能为负数", "bad_request"
	}
	maxChars := config.SummaryPageChars
	if maxChars <= 0 {
		maxChars = 4000
	}
	if raw, ok := args["max_chars"]; ok && raw != nil && valueStr(raw) != "" {
		n, ok := parseIntAny(raw)
		if !ok {
			return 0, 0, "max_chars 必须是整数", "bad_request"
		}
		maxChars = n
	}
	if maxChars <= 0 {
		return 0, 0, "max_chars 必须大于 0", "bad_request"
	}
	return offset, maxChars, "", ""
}

func sliceRunes(s string, start, end int) string {
	if start < 0 {
		start = 0
	}
	runes := []rune(s)
	if start >= len(runes) {
		return ""
	}
	if end < 0 || end > len(runes) {
		end = len(runes)
	}
	if end <= start {
		return ""
	}
	return string(runes[start:end])
}

func doSummaryGet(threadID string, args map[string]any) (map[string]any, error) {
	latest := 0
	if cur, ok := db.GetCurrentSummary(threadID); ok && cur != nil {
		latest = cur.Version
	}
	req, hasReq := args["version"]
	if !hasReq || req == nil {
		req, hasReq = args["base_version"]
	}
	version := latest
	if hasReq && req != nil && valueStr(req) != "" {
		v, ok := parseIntAny(req)
		if !ok {
			return nil, db.WorkStateErrorFrom("version 必须是整数", "bad_request", nil)
		}
		version = v
	}
	offset, maxChars, errMsg, code := parsePageArgs(args)
	if errMsg != "" {
		return nil, db.WorkStateErrorFrom(errMsg, code, nil)
	}
	if version <= 0 {
		return map[string]any{
			"kind": "summary", "thread_id": threadID, "version": 0,
			"latest_version": latest, "total_chars": 0,
			"offset": 0, "content": "", "next_offset": nil,
			"source": "", "created_at": nil,
		}, nil
	}
	row, ok := db.GetSummaryVersion(threadID, version)
	if !ok || row == nil {
		return nil, db.WorkStateErrorFrom(
			fmt.Sprintf("摘要版本 v%d 不存在", version), "not_found",
			map[string]any{"version": version, "latest_version": latest})
	}
	content := row.Content
	runes := []rune(content)
	total := len(runes)
	page := sliceRunes(content, offset, offset+maxChars)
	pageLen := utf8.RuneCountInString(page)
	end := offset + pageLen
	var nextOffset any
	if end < total {
		nextOffset = end
	}
	return map[string]any{
		"kind": "summary", "thread_id": threadID, "version": version,
		"latest_version": latest, "total_chars": total,
		"offset": offset, "content": page, "next_offset": nextOffset,
		"source": row.Source, "created_at": row.CreatedAt,
	}, nil
}

func doSummaryEdit(threadID string, args map[string]any, sessionID string, sink events.Sink) (map[string]any, error) {
	baseRaw, hasBase := args["base_version"]
	if !hasBase || baseRaw == nil || valueStr(baseRaw) == "" {
		return nil, db.WorkStateErrorFrom(
			"summary_edit 需要 base_version（当前摘要版本）", "missing_base_version", nil)
	}
	base, ok := parseIntAny(baseRaw)
	if !ok {
		return nil, db.WorkStateErrorFrom("base_version 必须是整数", "bad_request", nil)
	}
	current, hasCurrent := db.GetCurrentSummary(threadID)
	currentVersion := 0
	oldContent := ""
	if hasCurrent && current != nil {
		currentVersion = current.Version
		oldContent = current.Content
	}
	if base != currentVersion {
		return nil, db.NewVersionConflictError(currentVersion, base)
	}
	oldRaw, oldPresent := args["old_text"]
	hasOld := oldPresent && oldRaw != nil && valueStr(oldRaw) != ""
	newRaw, newPresent := args["new_text"]
	hasNew := newPresent && newRaw != nil
	if !hasOld && (!hasNew || valueStr(newRaw) == "") {
		return nil, db.WorkStateErrorFrom(
			"summary_edit 需要 old_text（局部替换）或 new_text（追加）", "bad_request", nil)
	}
	var newContent string
	var changedAt int
	if hasOld {
		oldS := valueStr(oldRaw)
		count := strings.Count(oldContent, oldS)
		if count == 0 {
			return nil, db.WorkStateErrorFrom("old_text 在摘要中未找到", "old_text_not_found", nil)
		}
		if count > 1 {
			return nil, db.WorkStateErrorFrom(
				fmt.Sprintf("old_text 在摘要中匹配到 %d 处，不唯一；请提供更长的唯一片段", count),
				"old_text_not_unique", map[string]any{"matches": count})
		}
		newS := ""
		if hasNew {
			newS = valueStr(newRaw)
		}
		bytePos := strings.Index(oldContent, oldS)
		if bytePos < 0 {
			bytePos = 0
		}
		changedAt = utf8.RuneCountInString(oldContent[:bytePos])
		newContent = strings.Replace(oldContent, oldS, newS, 1)
	} else {
		newS := valueStr(newRaw)
		changedAt = utf8.RuneCountInString(oldContent)
		if strings.TrimSpace(oldContent) != "" {
			sep := ""
			if !strings.HasSuffix(oldContent, "\n") {
				sep = "\n"
			}
			newContent = oldContent + sep + newS
		} else {
			newContent = newS
		}
	}
	saved, err := db.SaveSummary(
		threadID, newContent, db.SourceModelEdit, sessionID, &base)
	if err != nil {
		return nil, err
	}
	events.SummaryChanged(sink, threadID, saved.Version, saved.Source, saved.Length)
	return map[string]any{
		"kind":         "summary",
		"thread_id":    threadID,
		"version":      saved.Version,
		"base_version": base,
		"source":       saved.Source,
		"length":       saved.Length,
		"chars":        saved.Length,
		"changed_at":   changedAt,
		"position":     changedAt,
		"note": fmt.Sprintf(
			"新摘要版本 v%d 已保存；当前会话固定的摘要未变，"+
				"新版本供后续会话或下一次压缩使用（本次未压缩上下文）。", saved.Version),
	}, nil
}

func todoAddItemsArg(args map[string]any) []any {
	items, hasItems := args["items"]
	if !hasItems || items == nil {
		if content, ok := args["content"]; ok && content != nil {
			return []any{map[string]any{"content": content}}
		}
		return nil
	}
	switch list := items.(type) {
	case []any:
		return list
	case []map[string]any:
		out := make([]any, 0, len(list))
		for _, it := range list {
			out = append(out, it)
		}
		return out
	}
	return nil
}

func todoUpdateItemsArg(args map[string]any) []map[string]any {
	if raw, ok := args["items"]; ok && raw != nil {
		switch list := raw.(type) {
		case []any:
			out := make([]map[string]any, 0, len(list))
			for _, it := range list {
				if m, ok := it.(map[string]any); ok {
					out = append(out, m)
				} else {
					out = append(out, nil)
				}
			}
			return out
		case []map[string]any:
			return list
		}
		return nil
	}
	if id, ok := args["id"]; ok && id != nil {
		u := map[string]any{"id": id}
		if c, ok := args["content"]; ok && c != nil {
			u["content"] = c
		}
		if s, ok := args["status"]; ok && s != nil {
			u["status"] = s
		}
		return []map[string]any{u}
	}
	return nil
}

// WorkState 工具入口（无 sink 时事件静默）。
func WorkState(args map[string]any, sessionID string) string {
	return WorkStateWithSink(nil, args, sessionID)
}

// WorkStateWithSink work_state 工具入口：返回统一 ok/error 信封字符串。
func WorkStateWithSink(sink events.Sink, arguments map[string]any, sessionID string) string {
	args := arguments
	if args == nil {
		args = map[string]any{}
	}
	action := strings.TrimSpace(valueStr(args["action"]))
	valid := false
	for _, a := range todoActions {
		if action == a {
			valid = true
			break
		}
	}
	if !valid {
		return envelope.Error(
			fmt.Sprintf("未知 action：%s（可选 %s）", action, strings.Join(todoActions, "/")),
			"bad_request")
	}
	if sessionID == "" {
		return envelope.Error("无法确定当前会话，work_state 未执行", "no_session")
	}
	threadID := db.GetThreadIDForSession(sessionID, true)
	if threadID == "" {
		return envelope.Error("无法确定当前线程", "internal")
	}
	var result map[string]any
	var err error
	switch action {
	case "todo_list":
		result = db.ListTodoItems(threadID, false)
	case "todo_add":
		items := todoAddItemsArg(args)
		if len(items) == 0 {
			return envelope.Error("todo_add 需要 items 数组（元素为 {content}）", "bad_request")
		}
		base, errMsg := optionalBaseVersion(args)
		if errMsg != "" {
			return envelope.Error(errMsg, "bad_request")
		}
		result, err = db.AddTodoItems(threadID, items, base)
		if err == nil {
			events.TodoChanged(sink, threadID, intOfAny(result["version"]),
				result["counts"].(map[string]int), changedNumbers(result["changes"]))
		}
	case "todo_update":
		updates := todoUpdateItemsArg(args)
		if len(updates) == 0 {
			return envelope.Error(
				"todo_update 需要 items 数组（{id, content?, status?}）或 id", "bad_request")
		}
		base, errMsg := optionalBaseVersion(args)
		if errMsg != "" {
			return envelope.Error(errMsg, "bad_request")
		}
		result, err = db.UpdateTodoItems(threadID, updates, base, true)
		if err == nil && len(changedNumbers(result["changes"])) > 0 {
			events.TodoChanged(sink, threadID, intOfAny(result["version"]),
				result["counts"].(map[string]int), changedNumbers(result["changes"]))
		}
	case "summary_get":
		result, err = doSummaryGet(threadID, args)
	case "summary_edit":
		result, err = doSummaryEdit(threadID, args, sessionID, sink)
	}
	if err != nil {
		return workErrEnvelope(err)
	}
	return envelope.Ok(result)
}

func intOfAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return 0
}

// ===== Todo 注入块 =====

func escapeTodoText(text string) string {
	original := text
	var s string
	if strings.ContainsAny(original, "\r\n") {
		s = strings.Join(strings.Fields(original), " ")
	} else {
		s = original
	}
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func clipPendingText(text string, limit int) (string, bool) {
	if limit <= 0 {
		return "", true
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text, false
	}
	marker := "…（已截断）"
	markerLen := utf8.RuneCountInString(marker)
	if limit <= markerLen+1 {
		keep := limit - 1
		if keep < 1 {
			keep = 1
		}
		if keep > len(runes) {
			keep = len(runes)
		}
		return string(runes[:keep]) + "…", true
	}
	keep := limit - markerLen
	head := strings.TrimRightFunc(string(runes[:keep]), unicode.IsSpace)
	return head + marker, true
}

// BuildTodoBlockFromItems 按注入预算渲染 <todo> 块；无 pending/in_progress 时返回空串。
func BuildTodoBlockFromItems(items []map[string]any, version int, counts map[string]int, maxItems, maxChars int) string {
	if maxItems <= 0 {
		maxItems = config.TodoInjectMaxItems
		if maxItems <= 0 {
			maxItems = 20
		}
	}
	if maxChars <= 0 {
		maxChars = config.TodoInjectMaxChars
		if maxChars <= 0 {
			maxChars = 2000
		}
	}
	var inProgress, pending []map[string]any
	for _, it := range items {
		if it == nil {
			continue
		}
		status := valueStr(it["status"])
		if status == "in_progress" {
			inProgress = append(inProgress, it)
		} else if status == "pending" {
			pending = append(pending, it)
		}
	}
	if len(inProgress) == 0 && len(pending) == 0 {
		return ""
	}
	if counts == nil {
		counts = map[string]int{}
		for _, it := range items {
			if it == nil {
				continue
			}
			counts[valueStr(it["status"])]++
		}
	}
	completed := counts["done"] + counts["cancelled"]
	header := fmt.Sprintf("<todo version=\"%d\">", version)
	closing := "</todo>"
	labels := db.TodoStatusLabels

	var lines []string
	used := utf8.RuneCountInString(header) + utf8.RuneCountInString(closing) + 2
	for _, it := range inProgress {
		text := escapeTodoText(valueStr(it["content"]))
		num := intOfAny(it["number"])
		label := labels["in_progress"]
		if label == "" {
			label = "进行中"
		}
		line := fmt.Sprintf("#%d [%s] %s", num, label, text)
		lines = append(lines, line)
		used += utf8.RuneCountInString(line) + 1
	}

	var pendingLines []string
	pendingLimit := maxItems - len(inProgress)
	if pendingLimit < 0 {
		pendingLimit = 0
	}
	shownPending := 0
	for _, it := range pending {
		if shownPending >= pendingLimit {
			break
		}
		text := escapeTodoText(valueStr(it["content"]))
		label := labels["pending"]
		if label == "" {
			label = "待处理"
		}
		prefix := fmt.Sprintf("#%d [%s] ", intOfAny(it["number"]), label)
		remaining := maxChars - used - 1
		if remaining <= utf8.RuneCountInString(prefix)+4 {
			break
		}
		avail := remaining - utf8.RuneCountInString(prefix)
		clipped, truncated := clipPendingText(text, avail)
		line := prefix + clipped
		pendingLines = append(pendingLines, line)
		used += utf8.RuneCountInString(line) + 1
		shownPending++
		if truncated {
			break
		}
	}

	unshownPending := len(pending) - shownPending
	hiddenTotal := completed + unshownPending
	cancelled := counts["cancelled"]
	footer := ""
	if hiddenTotal > 0 {
		doneWord := "已完成"
		if cancelled > 0 {
			doneWord = "已完成/已取消"
		}
		if unshownPending > 0 && completed > 0 {
			footer = fmt.Sprintf("（另有 %d 项未展示（含 %d 项%s）；完整清单可用 work_state 查看）",
				unshownPending, completed, doneWord)
		} else if unshownPending > 0 {
			footer = fmt.Sprintf("（另有 %d 项待处理未展示；完整清单可用 work_state 查看）", unshownPending)
		} else {
			footer = fmt.Sprintf("（另有 %d 项%s；完整清单可用 work_state 查看）", completed, doneWord)
		}
	}
	if footer != "" && used+utf8.RuneCountInString(footer) > maxChars {
		shortFooter := fmt.Sprintf("（另有 %d 项未展示；可用 work_state 查看）", hiddenTotal)
		if used+utf8.RuneCountInString(shortFooter) <= maxChars {
			footer = shortFooter
		} else {
			for len(pendingLines) > 0 && used+utf8.RuneCountInString(footer) > maxChars {
				dropped := pendingLines[len(pendingLines)-1]
				pendingLines = pendingLines[:len(pendingLines)-1]
				used -= utf8.RuneCountInString(dropped) + 1
				shownPending--
				unshownPending = len(pending) - shownPending
				hiddenTotal = completed + unshownPending
			}
			if hiddenTotal > 0 {
				footer = fmt.Sprintf("（另有 %d 项未展示；可用 work_state 查看）", hiddenTotal)
			} else {
				footer = ""
			}
		}
	}
	parts := []string{header}
	parts = append(parts, lines...)
	parts = append(parts, pendingLines...)
	if footer != "" {
		parts = append(parts, footer)
	}
	parts = append(parts, closing)
	return strings.Join(parts, "\n")
}

// TodoBlockForThread 取线程当前 todo 注入块与版本。
func TodoBlockForThread(threadID string) (string, int) {
	if threadID == "" {
		return "", 0
	}
	data := db.ListTodoItems(threadID, false)
	items, _ := data["items"].([]map[string]any)
	version := intOfAny(data["version"])
	counts, _ := data["counts"].(map[string]int)
	block := BuildTodoBlockFromItems(items, version, counts,
		config.TodoInjectMaxItems, config.TodoInjectMaxChars)
	return block, version
}

// TodoBlockForSession 按会话解析线程并取 todo 注入块。
func TodoBlockForSession(sessionID string) (string, int) {
	if sessionID == "" {
		return "", 0
	}
	threadID := db.GetThreadIDForSession(sessionID, false)
	if threadID == "" {
		return "", 0
	}
	return TodoBlockForThread(threadID)
}
