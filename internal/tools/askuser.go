package tools

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/term"

	"go-shell/internal/envelope"
)

const (
	taskMaxOptions        = 20
	taskMaxQuestions      = 12
	taskMaxTotalQuestions = 40
	taskMaxDepth          = 4
	taskMaxAttempts       = 3
	taskCustomLabel       = "自定义输入…"
)

// apiMode 由 server.Run 打开：服务端进程即使 stdin 是终端也不应该抢输入。
var (
	apiMode bool
	askMu   sync.Mutex
)

// SetAPIMode 标记当前进程是 HTTP 服务端（ask_user 走 not_interactive 路径）。
func SetAPIMode(v bool) { apiMode = v }

type askOption struct {
	Label       string
	Value       string
	HasValue    bool
	Description string
	Next        []askQuestion
}

type askQuestion struct {
	Question string
	Header   string
	Options  []askOption
	Default  int // 0 = 无默认
}

type askEntry struct {
	Index     int        `json:"index"`
	Answer    string     `json:"answer"`
	Custom    bool       `json:"custom"`
	Value     string     `json:"value,omitempty"`
	Question  string     `json:"question,omitempty"`
	Header    string     `json:"header,omitempty"`
	Followups []askEntry `json:"followups,omitempty"`
}

type askState struct {
	answers []string
	strict  bool
	seq     int
	reader  *bufio.Reader
}

func askString(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func askInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	}
	return 0, false
}

func normalizeAskQuestions(raw any, where string, depth int, total *int, requireText bool) ([]askQuestion, error) {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("%s 必须是非空问题数组", where)
	}
	if len(list) > taskMaxQuestions {
		return nil, fmt.Errorf("%s 最多 %d 个问题（收到 %d 个）", where, taskMaxQuestions, len(list))
	}
	out := make([]askQuestion, 0, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s[%d] 必须是对象，形如 {question, options}", where, i+1)
		}
		text := askString(m["question"])
		if text == "" {
			text = askString(m["prompt"])
		}
		header := askString(m["header"])
		if header == "" {
			header = askString(m["title"])
		}
		if requireText && text == "" && header == "" {
			return nil, fmt.Errorf("%s[%d] 缺少 question", where, i+1)
		}
		options, err := normalizeAskOptions(m["options"], fmt.Sprintf("%s[%d]", where, i+1), depth, total)
		if err != nil {
			return nil, err
		}
		*total = *total + 1
		if *total > taskMaxTotalQuestions {
			return nil, fmt.Errorf("问题总数超过上限 %d 个（含分支）", taskMaxTotalQuestions)
		}
		q := askQuestion{Question: text, Header: header, Options: options}
		if def, ok := askInt(m["default"]); ok {
			if def < 1 || def > len(options) {
				return nil, fmt.Errorf("%s[%d].default 超出范围（1-%d）: %d", where, i+1, len(options), def)
			}
			q.Default = def
		}
		out = append(out, q)
	}
	return out, nil
}

func normalizeAskOptions(raw any, where string, depth int, total *int) ([]askOption, error) {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("%s.options 必须是非空数组", where)
	}
	if len(list) > taskMaxOptions {
		return nil, fmt.Errorf("%s.options 最多 %d 项（收到 %d 项）", where, taskMaxOptions, len(list))
	}
	out := make([]askOption, 0, len(list))
	for i, item := range list {
		itemWhere := fmt.Sprintf("%s.options[%d]", where, i+1)
		opt := askOption{}
		var branchRaw any
		switch v := item.(type) {
		case string:
			opt.Label = strings.TrimSpace(v)
		case map[string]any:
			opt.Label = askString(v["label"])
			if opt.Label == "" {
				opt.Label = askString(v["name"])
			}
			if opt.Label == "" {
				opt.Label = askString(v["value"])
			}
			if value, has := v["value"]; has {
				opt.Value, opt.HasValue = fmt.Sprint(value), true
			}
			opt.Description = askString(v["description"])
			if opt.Description == "" {
				opt.Description = askString(v["desc"])
			}
			branchRaw = v["next"]
			if branchRaw == nil {
				branchRaw = v["followups"]
			}
		default:
			return nil, fmt.Errorf("第 %d 项既不是字符串也不是对象", i+1)
		}
		if opt.Label == "" {
			return nil, fmt.Errorf("第 %d 项缺少 label", i+1)
		}
		if branchRaw != nil {
			if _, ok := branchRaw.([]any); !ok {
				if _, ok := branchRaw.(map[string]any); ok {
					branchRaw = []any{branchRaw}
				} else {
					return nil, fmt.Errorf("%s.next 必须是非空问题数组", itemWhere)
				}
			}
			if depth >= taskMaxDepth {
				return nil, fmt.Errorf("分支追问最多 %d 层（%s.next 超限）", taskMaxDepth, itemWhere)
			}
			branch, err := normalizeAskQuestions(branchRaw, itemWhere+".next", depth+1, total, false)
			if err != nil {
				return nil, err
			}
			opt.Next = branch
		}
		out = append(out, opt)
	}
	return out, nil
}

func parseAskQuestions(args map[string]any) ([]askQuestion, error) {
	total := 0
	if raw, ok := args["questions"]; ok && raw != nil {
		return normalizeAskQuestions(raw, "questions", 1, &total, true)
	}
	if args["options"] == nil {
		return nil, fmt.Errorf("缺少 options：单个问题用 question + options，多个问题用 questions")
	}
	single := map[string]any{"question": args["question"], "options": args["options"], "default": args["default"]}
	return normalizeAskQuestions([]any{single}, "question", 1, &total, false)
}

func parseAskAnswers(args map[string]any) ([]string, error) {
	var answers []string
	if raw, ok := args["answers"]; ok && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("answers 必须是数组（按实际提问顺序排列）")
		}
		for _, v := range list {
			if v == nil {
				answers = append(answers, "")
			} else {
				answers = append(answers, strings.TrimSpace(fmt.Sprint(v)))
			}
		}
	}
	if len(answers) == 0 && args["answer"] != nil {
		text := strings.TrimSpace(fmt.Sprint(args["answer"]))
		if text == "" {
			return nil, fmt.Errorf("answer 不能为空")
		}
		answers = append(answers, text)
	}
	return answers, nil
}

func classifyAsk(text string, q askQuestion) (kind string, idx int, custom string, ok bool) {
	n := len(q.Options)
	if text == "" {
		if q.Default > 0 {
			return "option", q.Default - 1, "", true
		}
		return "", 0, "", false
	}
	if k, err := strconv.Atoi(text); err == nil {
		if k >= 1 && k <= n {
			return "option", k - 1, "", true
		}
		if k == n+1 {
			return "custom", 0, "", true
		}
	}
	for i, opt := range q.Options {
		if text == opt.Label {
			return "option", i, "", true
		}
	}
	for i, opt := range q.Options {
		if opt.HasValue && text == opt.Value {
			return "option", i, "", true
		}
	}
	return "custom_text", 0, text, true
}

func resolveAskAnswer(text string, q askQuestion) (string, int, string, error) {
	kind, idx, custom, ok := classifyAsk(text, q)
	where := q.Question
	if where == "" {
		where = q.Header
	}
	if !ok {
		return "", 0, "", fmt.Errorf("答案 %q 不匹配问题「%s」的序号（1-%d）或选项原文", text, where, len(q.Options))
	}
	if kind == "custom" {
		return "", 0, "", fmt.Errorf("答案 %q 命中了「%s」的「自定义输入」项，请直接传自定义内容", text, where)
	}
	return kind, idx, custom, nil
}

func renderAskTree(questions []askQuestion, indent int) []string {
	pad := strings.Repeat("  ", indent)
	var lines []string
	for _, q := range questions {
		title := q.Question
		if title == "" {
			title = q.Header
		}
		if title == "" {
			title = "请选择"
		}
		if q.Header != "" && q.Question != "" {
			title = q.Header + "：" + q.Question
		}
		lines = append(lines, pad+"❓ "+title)
		for i, opt := range q.Options {
			desc := ""
			if opt.Description != "" {
				desc = " — " + opt.Description
			}
			mark := ""
			if q.Default == i+1 {
				mark = "（默认）"
			}
			lines = append(lines, fmt.Sprintf("%s  %d) %s%s%s", pad, i+1, opt.Label, desc, mark))
			if len(opt.Next) > 0 {
				lines = append(lines, fmt.Sprintf("%s     ↳ 选「%s」后追问：", pad, opt.Label))
				lines = append(lines, renderAskTree(opt.Next, indent+2)...)
			}
		}
		lines = append(lines, fmt.Sprintf("%s  %d) %s", pad, len(q.Options)+1, taskCustomLabel))
	}
	return lines
}

func needInputMessage(questions []askQuestion, head string) string {
	if head == "" {
		head = "当前没有可读的输入（不是终端，stdin 也没有可用数据）"
	}
	lines := []string{
		head + "：请把下面的问题原样发给用户，拿到回复后再调用 ask_user 并传 " +
			"answers=按实际提问顺序排列的回复数组（单问题也可用 answer），或用管道把答案喂给 stdin。",
		"",
	}
	lines = append(lines, renderAskTree(questions, 0)...)
	return strings.Join(lines, "\n")
}

func printAskChoices(q askQuestion, seq int) {
	title := q.Question
	if title == "" {
		title = q.Header
	}
	if title == "" {
		title = "请选择"
	}
	fmt.Fprintf(os.Stderr, "\n❓ [%d] %s\n", seq, title)
	for i, opt := range q.Options {
		desc := ""
		if opt.Description != "" {
			desc = " — " + opt.Description
		}
		fmt.Fprintf(os.Stderr, "  %d) %s%s\n", i+1, opt.Label, desc)
	}
	fmt.Fprintf(os.Stderr, "  %d) %s\n", len(q.Options)+1, taskCustomLabel)
}

func readAskLine(state *askState, prompt string) (string, error) {
	if prompt != "" {
		fmt.Fprint(os.Stderr, prompt)
	}
	line, err := state.reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", fmt.Errorf("没有读到输入（stdin 已关闭），已取消")
	}
	return strings.TrimSpace(line), nil
}

func askInteractive(q askQuestion, state *askState) (string, int, string, error) {
	state.seq++
	printAskChoices(q, state.seq)
	n := len(q.Options)
	prompt := fmt.Sprintf("请选择 [1-%d]: ", n+1)
	if q.Default > 0 {
		prompt = fmt.Sprintf("请选择 [1-%d，回车默认 %d]: ", n+1, q.Default)
	}
	for attempt := 0; attempt < taskMaxAttempts; attempt++ {
		text, err := readAskLine(state, prompt)
		if err != nil {
			return "", 0, "", err
		}
		kind, idx, custom, ok := classifyAsk(text, q)
		if !ok {
			fmt.Fprintf(os.Stderr, "  序号超出范围，请输入 1-%d，或直接输入自定义内容。\n", n+1)
			continue
		}
		if kind == "custom" {
			for j := 0; j < taskMaxAttempts; j++ {
				text, err = readAskLine(state, "请输入自定义内容: ")
				if err != nil {
					return "", 0, "", err
				}
				if text != "" {
					return "custom_text", 0, text, nil
				}
				fmt.Fprintln(os.Stderr, "  内容不能为空，请重新输入。")
			}
			return "", 0, "", fmt.Errorf("自定义输入为空或已中断，已取消")
		}
		return kind, idx, custom, nil
	}
	return "", 0, "", fmt.Errorf("输入无效次数过多，已取消")
}

func runAskQuestions(questions []askQuestion, state *askState) ([]askEntry, error) {
	var entries []askEntry
	for pos, q := range questions {
		var kind string
		var idx int
		var custom string
		var err error
		if len(state.answers) > 0 {
			text := state.answers[0]
			state.answers = state.answers[1:]
			kind, idx, custom, err = resolveAskAnswer(text, q)
			if err != nil {
				return nil, err
			}
		} else {
			if state.strict {
				return nil, fmt.Errorf("%s\n\n还需要回答：\n%s", needInputMessage(questions[pos:], "answers 不够用（回填模式下不会再去读终端）"), strings.Join(renderAskTree(questions[pos:], 0), "\n"))
			}
			kind, idx, custom, err = askInteractive(q, state)
			if err != nil {
				return nil, err
			}
		}
		entry := askEntry{}
		if kind == "option" {
			opt := q.Options[idx]
			entry.Index, entry.Answer, entry.Custom = idx+1, opt.Label, false
			if opt.HasValue && opt.Value != opt.Label {
				entry.Value = opt.Value
			}
			if len(opt.Next) > 0 {
				followups, err := runAskQuestions(opt.Next, state)
				if err != nil {
					return nil, err
				}
				entry.Followups = followups
			}
		} else {
			entry.Index, entry.Answer, entry.Custom = len(q.Options)+1, custom, true
		}
		entry.Question, entry.Header = q.Question, q.Header
		entries = append(entries, entry)
	}
	return entries, nil
}

func countAskEntries(entries []askEntry) int {
	total := 0
	for _, e := range entries {
		total += 1 + countAskEntries(e.Followups)
	}
	return total
}

// AskUser 原生 ask_user 工具入口（对应 core/tools/ask_user.py）。
func AskUser(args map[string]any) string {
	askMu.Lock()
	defer askMu.Unlock()

	questions, err := parseAskQuestions(args)
	if err != nil {
		return envelope.Error(err.Error(), "invalid_argument")
	}
	answers, err := parseAskAnswers(args)
	if err != nil {
		return envelope.Error(err.Error(), "invalid_argument")
	}
	interactive := !apiMode && term.IsTerminal(int(os.Stdin.Fd()))
	if len(answers) == 0 && !interactive {
		return envelope.Error(needInputMessage(questions, ""), "not_interactive")
	}
	state := &askState{answers: answers, strict: len(answers) > 0, reader: bufio.NewReader(os.Stdin)}
	entries, err := runAskQuestions(questions, state)
	if err != nil {
		return envelope.Error(err.Error(), "cancelled")
	}
	if len(entries) == 1 && len(entries[0].Followups) == 0 {
		e := entries[0]
		result := map[string]any{"index": e.Index, "answer": e.Answer, "custom": e.Custom}
		if e.Question != "" {
			result["question"] = e.Question
		}
		if e.Value != "" {
			result["value"] = e.Value
		}
		return envelope.Ok(result)
	}
	return envelope.Ok(map[string]any{"count": countAskEntries(entries), "answers": entries})
}
