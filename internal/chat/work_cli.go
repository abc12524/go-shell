package chat

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"

	"go-shell/internal/db"
	"go-shell/internal/events"
)

// TodoAction --todo 系列动作：(动作, 参数)。
type TodoAction struct {
	Action string
	Params []string
}

// SummaryAction --summary 系列动作：(动作, 参数)。
type SummaryAction struct {
	Action string
	Params []string
}

var todoCLIActions = []string{
	"list", "add", "update", "content", "status", "set-status",
	"done", "complete", "completed", "cancel", "cancelled", "canceled",
	"pending", "todo", "in_progress", "progress", "doing",
	"delete", "remove", "del",
}

var todoCLIStatusAliases = map[string]string{
	"done": "done", "complete": "done", "completed": "done",
	"cancel": "cancelled", "cancelled": "cancelled", "canceled": "cancelled",
	"pending": "pending", "todo": "pending",
	"in_progress": "in_progress", "progress": "in_progress",
	"doing": "in_progress",
}

var knownOptionTokens = map[string]bool{
	"-h": true, "--host": true,
	"-u": true, "--update": true,
	"-U": true, "--update-skills": true,
	"-n": true, "--new": true,
	"-S": true, "--skill": true,
	"-I": true, "--install": true,
	"-D": true, "--delete": true,
	"-s": true, "--session": true,
	"-k": true, "--key": true,
	"-m": true, "--model": true,
	"-c": true, "--config": true,
	"--todo": true, "-T": true, "--todo-list": true, "--todo-add": true,
	"--todo-update": true, "--todo-delete": true,
	"--summary": true, "--summary-get": true, "--summary-edit": true, "--summary-set": true,
}

var summaryVersionPattern = regexp.MustCompile(`^#?\d+$`)

func takeTokensUntilOption(args []string, start int) ([]string, int) {
	var tokens []string
	j := start
	for j < len(args) && !knownOptionTokens[args[j]] {
		tokens = append(tokens, args[j])
		j++
	}
	return tokens, j
}

func parseTodoAction(args []string, i int, flag string) (*TodoAction, int, string) {
	switch flag {
	case "--todo-list":
		return &TodoAction{Action: "list"}, i + 1, ""
	case "--todo-add":
		tokens, j := takeTokensUntilOption(args, i+1)
		text := strings.TrimSpace(strings.Join(tokens, " "))
		if text == "" {
			return nil, i, "--todo-add 需要待办内容"
		}
		return &TodoAction{Action: "add", Params: []string{text}}, j, ""
	case "--todo-update":
		tokens, j := takeTokensUntilOption(args, i+1)
		if len(tokens) < 2 {
			return nil, i, "--todo-update 需要 <编号> <状态|内容>"
		}
		return &TodoAction{Action: "update", Params: tokens}, j, ""
	case "--todo-delete":
		tokens, j := takeTokensUntilOption(args, i+1)
		if len(tokens) == 0 {
			return nil, i, "--todo-delete 需要 <编号>"
		}
		return &TodoAction{Action: "delete", Params: []string{tokens[0]}}, j, ""
	}

	action := ""
	j := i + 1
	if i+1 < len(args) && contains(todoCLIActions, args[i+1]) {
		action = args[i+1]
		j = i + 2
	} else {
		return &TodoAction{Action: "list"}, i + 1, ""
	}
	if action == "list" {
		return &TodoAction{Action: "list"}, j, ""
	}
	if action == "add" {
		tokens, j2 := takeTokensUntilOption(args, j)
		text := strings.TrimSpace(strings.Join(tokens, " "))
		if text == "" {
			return nil, i, "--todo add 需要待办内容"
		}
		return &TodoAction{Action: "add", Params: []string{text}}, j2, ""
	}
	if action == "delete" || action == "remove" || action == "del" {
		tokens, j2 := takeTokensUntilOption(args, j)
		if len(tokens) == 0 {
			return nil, i, "--todo delete 需要 <编号>"
		}
		return &TodoAction{Action: "delete", Params: []string{tokens[0]}}, j2, ""
	}
	if action == "content" {
		tokens, j2 := takeTokensUntilOption(args, j)
		if len(tokens) < 2 {
			return nil, i, "--todo content 需要 <编号> <内容>"
		}
		return &TodoAction{Action: "content", Params: []string{tokens[0], strings.Join(tokens[1:], " ")}}, j2, ""
	}
	if action == "status" || action == "set-status" {
		tokens, j2 := takeTokensUntilOption(args, j)
		if len(tokens) < 2 {
			return nil, i, "--todo status 需要 <编号> <状态>"
		}
		return &TodoAction{Action: "status", Params: []string{tokens[0], tokens[1]}}, j2, ""
	}
	if mapped, ok := todoCLIStatusAliases[action]; ok {
		tokens, j2 := takeTokensUntilOption(args, j)
		if len(tokens) == 0 {
			return nil, i, fmt.Sprintf("--todo %s 需要 <编号>", action)
		}
		return &TodoAction{Action: mapped, Params: []string{tokens[0]}}, j2, ""
	}
	tokens, j2 := takeTokensUntilOption(args, j)
	if len(tokens) < 2 {
		return nil, i, "--todo update 需要 <编号> <状态|内容>"
	}
	return &TodoAction{Action: "update", Params: tokens}, j2, ""
}

func parseSummaryAction(args []string, i int, flag string) (*SummaryAction, int, string) {
	switch flag {
	case "--summary-get":
		var ver []string
		j := i + 1
		if j < len(args) && !knownOptionTokens[args[j]] && !strings.HasPrefix(args[j], "-") {
			ver = []string{args[j]}
			j++
		}
		return &SummaryAction{Action: "get", Params: ver}, j, ""
	case "--summary-edit":
		return &SummaryAction{Action: "edit"}, i + 1, ""
	case "--summary-set":
		tokens, j := takeTokensUntilOption(args, i+1)
		text := strings.TrimSpace(strings.Join(tokens, " "))
		if text == "" {
			return nil, i, "--summary-set 需要摘要内容"
		}
		return &SummaryAction{Action: "set", Params: []string{text}}, j, ""
	}

	if i+1 < len(args) && (args[i+1] == "get" || args[i+1] == "view" || args[i+1] == "show") {
		j := i + 2
		var ver []string
		if j < len(args) && !knownOptionTokens[args[j]] && !strings.HasPrefix(args[j], "-") &&
			summaryVersionPattern.MatchString(args[j]) {
			ver = []string{args[j]}
			j++
		}
		return &SummaryAction{Action: "get", Params: ver}, j, ""
	}
	if i+1 < len(args) && args[i+1] == "edit" {
		return &SummaryAction{Action: "edit"}, i + 2, ""
	}
	if i+1 < len(args) && args[i+1] == "set" {
		tokens, j := takeTokensUntilOption(args, i+2)
		text := strings.TrimSpace(strings.Join(tokens, " "))
		if text == "" {
			return nil, i, "--summary set 需要摘要内容"
		}
		return &SummaryAction{Action: "set", Params: []string{text}}, j, ""
	}
	if i+1 < len(args) && !knownOptionTokens[args[i+1]] && !strings.HasPrefix(args[i+1], "-") &&
		summaryVersionPattern.MatchString(args[i+1]) {
		return &SummaryAction{Action: "get", Params: []string{args[i+1]}}, i + 2, ""
	}
	return &SummaryAction{Action: "get"}, i + 1, ""
}

// ---------- CLI 工作状态文本操作 ----------

func workSessionID(opts *Options) (string, string) {
	if opts.SessionID != "" {
		if !db.SessionExists(opts.SessionID) {
			return "", fmt.Sprintf("会话 %s 不存在", opts.SessionID)
		}
		return opts.SessionID, ""
	}
	sid := db.GetActiveSessionID()
	if sid == "" {
		return "", "没有活跃会话（可用 -s <id> 指定已有会话）"
	}
	return sid, ""
}

func todoCLIStatusLabel(status string) string {
	if label, ok := db.TodoStatusLabels[status]; ok {
		return label
	}
	return status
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
	return 0
}

func strFromAny(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func workErrText(err error) (string, bool) {
	var vc *db.VersionConflict
	if errors.As(err, &vc) {
		return vc.Message, true
	}
	var wse *db.WorkStateError
	if errors.As(err, &wse) {
		return wse.Message, true
	}
	return "", false
}

func changedNumbersFromChanges(v any) []int {
	nums := []int{}
	switch changes := v.(type) {
	case []map[string]any:
		for _, ch := range changes {
			if ch != nil {
				if n, ok := ch["number"]; ok {
					nums = append(nums, intFromAny(n))
				}
			}
		}
	case []any:
		for _, raw := range changes {
			if ch, ok := raw.(map[string]any); ok {
				if n, ok := ch["number"]; ok {
					nums = append(nums, intFromAny(n))
				}
			}
		}
	}
	return nums
}

func firstChange(res map[string]any) map[string]any {
	switch changes := res["changes"].(type) {
	case []map[string]any:
		if len(changes) > 0 {
			return changes[0]
		}
	case []any:
		if len(changes) > 0 {
			if ch, ok := changes[0].(map[string]any); ok {
				return ch
			}
		}
	}
	return nil
}

func countsFromResult(res map[string]any) map[string]int {
	if c, ok := res["counts"].(map[string]int); ok {
		return c
	}
	return map[string]int{}
}

// RunTodoCLI 直接操作当前/指定会话的 todo（不调用模型、不创建会话）。
func RunTodoCLI(opts *Options, sink events.Sink) (string, int) {
	var b strings.Builder
	writeOut := func(format string, args ...any) {
		fmt.Fprintf(&b, format, args...)
	}
	fail := func(msg string) (string, int) {
		writeOut("%s\n", msg)
		return b.String(), 1
	}
	if opts.TodoAction == nil {
		return "", 0
	}
	sessionID, errText := workSessionID(opts)
	if errText != "" {
		return fail(errText)
	}
	work, err := db.EnsureSessionWork(sessionID, nil, nil)
	if err != nil {
		return fail(err.Error())
	}
	threadID, _ := work["thread_id"].(string)
	action, params := opts.TodoAction.Action, opts.TodoAction.Params

	if action == "list" {
		data := db.ListTodoItems(threadID, false)
		version := intFromAny(data["version"])
		counts, _ := data["counts"].(map[string]int)
		writeOut("线程 %s · todo v%d · 待处理 %d · 进行中 %d · 已完成 %d · 已取消 %d\n",
			threadID, version, counts["pending"], counts["in_progress"], counts["done"], counts["cancelled"])
		items := []map[string]any{}
		if raw, ok := data["items"]; ok {
			switch list := raw.(type) {
			case []map[string]any:
				items = list
			case []any:
				for _, it := range list {
					if m, ok := it.(map[string]any); ok {
						items = append(items, m)
					}
				}
			}
		}
		if len(items) == 0 {
			writeOut("  （暂无待办）\n")
			return b.String(), 0
		}
		for _, it := range items {
			writeOut("  #%d [%s] %s\n", intFromAny(it["number"]),
				todoCLIStatusLabel(strFromAny(it["status"])), strFromAny(it["content"]))
		}
		return b.String(), 0
	}

	if action == "add" {
		res, err := db.AddTodoItems(threadID, []any{params[0]}, nil)
		if err != nil {
			if msg, ok := workErrText(err); ok {
				return fail(msg)
			}
			return fail(err.Error())
		}
		version := intFromAny(res["version"])
		events.TodoChanged(sink, threadID, version, countsFromResult(res), changedNumbersFromChanges(res["changes"]))
		ch := firstChange(res)
		writeOut("已添加 todo #%d（v%d）：%s\n", intFromAny(ch["number"]), version, strFromAny(ch["content"]))
		return b.String(), 0
	}

	if action == "delete" {
		res, err := db.DeleteTodoItem(threadID, params[0], nil)
		if err != nil {
			if msg, ok := workErrText(err); ok {
				return fail(msg)
			}
			return fail(err.Error())
		}
		version := intFromAny(res["version"])
		events.TodoChanged(sink, threadID, version, countsFromResult(res), changedNumbersFromChanges(res["changes"]))
		deleted, _ := res["deleted"].(map[string]any)
		writeOut("已删除 todo #%d（v%d）\n", intFromAny(deleted["number"]), version)
		return b.String(), 0
	}

	ident := params[0]
	update := map[string]any{"id": ident}
	if action == "content" || action == "status" {
		update[action] = params[1]
	} else if contains(db.TodoStatuses, action) {
		update["status"] = action
	} else {
		rest := params[1:]
		if len(rest) == 1 && contains(db.TodoStatuses, rest[0]) {
			update["status"] = rest[0]
		} else if len(rest) >= 2 && (rest[0] == "status" || rest[0] == "set-status") {
			update["status"] = rest[1]
		} else if len(rest) >= 2 && (rest[0] == "content" || rest[0] == "text") {
			update["content"] = strings.Join(rest[1:], " ")
		} else if len(rest) > 0 && strings.HasPrefix(rest[0], "status=") {
			update["status"] = strings.SplitN(rest[0], "=", 2)[1]
		} else if len(rest) > 0 && strings.HasPrefix(rest[0], "content=") {
			parts := []string{strings.SplitN(rest[0], "=", 2)[1]}
			parts = append(parts, rest[1:]...)
			update["content"] = strings.Join(parts, " ")
		} else {
			update["content"] = strings.Join(rest, " ")
		}
	}
	if contentVal, ok := update["content"]; ok && strings.TrimSpace(strFromAny(contentVal)) == "" {
		return fail("待办内容不能为空")
	}
	res, err := db.UpdateTodoItems(threadID, []map[string]any{update}, nil, false)
	if err != nil {
		if msg, ok := workErrText(err); ok {
			return fail(msg)
		}
		return fail(err.Error())
	}
	version := intFromAny(res["version"])
	nums := changedNumbersFromChanges(res["changes"])
	if len(nums) > 0 {
		events.TodoChanged(sink, threadID, version, countsFromResult(res), nums)
		ch := firstChange(res)
		writeOut("已更新 todo #%d（v%d）：%s [%s]\n", intFromAny(ch["number"]), version,
			strFromAny(ch["content"]), todoCLIStatusLabel(strFromAny(ch["status"])))
	} else {
		writeOut("todo #%s 无变化（v%d）\n", ident, version)
	}
	return b.String(), 0
}

func parseSummaryVersion(raw string) (int, bool) {
	s := strings.TrimSpace(strings.TrimLeft(raw, "#"))
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// RunSummaryCLI 直接查看/编辑摘要（不调用模型、不压缩、不创建会话）。
func RunSummaryCLI(opts *Options, sink events.Sink) (string, int) {
	var b strings.Builder
	writeOut := func(format string, args ...any) {
		fmt.Fprintf(&b, format, args...)
	}
	fail := func(msg string) (string, int) {
		writeOut("%s\n", msg)
		return b.String(), 1
	}
	if opts.SummaryAction == nil {
		return "", 0
	}
	sessionID, errText := workSessionID(opts)
	if errText != "" {
		return fail(errText)
	}
	work, err := db.EnsureSessionWork(sessionID, nil, nil)
	if err != nil {
		return fail(err.Error())
	}
	threadID, _ := work["thread_id"].(string)
	action, params := opts.SummaryAction.Action, opts.SummaryAction.Params

	if action == "get" {
		var row *db.Summary
		var ok bool
		if len(params) > 0 {
			version, valid := parseSummaryVersion(params[0])
			if !valid {
				return fail(fmt.Sprintf("摘要版本必须是数字：%s", params[0]))
			}
			row, ok = db.GetSummaryVersion(threadID, version)
			if !ok || row == nil {
				return fail(fmt.Sprintf("摘要版本 v%d 不存在", version))
			}
		} else {
			row, ok = db.GetCurrentSummary(threadID)
		}
		if !ok || row == nil {
			writeOut("暂无摘要\n")
			return b.String(), 0
		}
		writeOut("摘要 v%d（来源 %s，%d 字符）\n", row.Version, row.Source, utf8.RuneCountInString(row.Content))
		writeOut("%s\n", row.Content)
		return b.String(), 0
	}

	if action == "set" {
		base := 0
		if current, ok := db.GetCurrentSummary(threadID); ok && current != nil {
			base = current.Version
		}
		saved, err := db.SaveSummary(threadID, params[0], db.SourceUserEdit, sessionID, &base)
		if err != nil {
			if msg, ok := workErrText(err); ok {
				return fail(msg)
			}
			return fail(err.Error())
		}
		events.SummaryChanged(sink, threadID, saved.Version, saved.Source, saved.Length)
		writeOut("摘要新版本 v%d 已保存（%d 字符，未触发压缩）\n", saved.Version, saved.Length)
		return b.String(), 0
	}

	baseVersion := 0
	oldText := ""
	if current, ok := db.GetCurrentSummary(threadID); ok && current != nil {
		baseVersion = current.Version
		oldText = current.Content
	}
	newText, path, err := editTextWithEditor(oldText)
	if err != nil {
		return fail(fmt.Sprintf("编辑摘要失败：%v", err))
	}
	if strings.TrimSpace(newText) == strings.TrimSpace(oldText) {
		_ = os.Remove(path)
		writeOut("摘要未修改（v%d）\n", baseVersion)
		return b.String(), 0
	}
	saved, err := db.SaveSummary(threadID, newText, db.SourceUserEdit, sessionID, &baseVersion)
	if err != nil {
		var vc *db.VersionConflict
		if errors.As(err, &vc) {
			writeOut("版本冲突：摘要已被修改为 v%d（你基于 v%d 编辑），本次未保存，未覆盖；编辑内容保留在 %s\n",
				vc.CurrentVersion, baseVersion, path)
			return b.String(), 1
		}
		if msg, ok := workErrText(err); ok {
			return fail(msg)
		}
		return fail(err.Error())
	}
	_ = os.Remove(path)
	events.SummaryChanged(sink, threadID, saved.Version, saved.Source, saved.Length)
	writeOut("摘要新版本 v%d 已保存（%d 字符，未触发压缩）\n", saved.Version, saved.Length)
	return b.String(), 0
}

func splitShellWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	inSingle := false
	inDouble := false
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if inSingle {
			if r == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if inDouble {
			if r == '"' {
				inDouble = false
			} else if r == '\\' && i+1 < len(runes) {
				i++
				cur.WriteRune(runes[i])
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		switch r {
		case ' ', '\t', '\n', '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case '\'':
			inSingle = true
			inWord = true
		case '"':
			inDouble = true
			inWord = true
		case '\\':
			if i+1 < len(runes) {
				i++
				cur.WriteRune(runes[i])
				inWord = true
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("编辑器命令引号未闭合")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

func editTextWithEditor(initialText string) (string, string, error) {
	f, err := os.CreateTemp("", "go-shell-summary-*.md")
	if err != nil {
		return "", "", err
	}
	path := f.Name()
	cleanup := func() {
		_ = os.Remove(path)
	}
	if _, err := f.WriteString(initialText); err != nil {
		_ = f.Close()
		cleanup()
		return "", "", err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", "", err
	}
	editor := strings.TrimSpace(os.Getenv("VISUAL"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("EDITOR"))
	}
	if editor == "" {
		if runtime.GOOS == "windows" {
			editor = "notepad"
		} else {
			editor = "vi"
		}
	}
	words, err := splitShellWords(editor)
	if err != nil {
		cleanup()
		return "", "", err
	}
	if len(words) == 0 {
		cleanup()
		return "", "", fmt.Errorf("编辑器命令为空")
	}
	cmdArgs := append(append([]string{}, words[1:]...), path)
	cmd := exec.Command(words[0], cmdArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		cleanup()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", "", fmt.Errorf("编辑器退出码 %d", exitErr.ExitCode())
		}
		return "", "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		cleanup()
		return "", "", err
	}
	return string(data), path, nil
}
