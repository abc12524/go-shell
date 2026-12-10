// Package notify 把技能留下的后台事件（nohup_run 的 inbox）注入上下文。
//
// 技能跑在自己的进程里，没法往上下文里说话，唯一能做的是留一份文件：
//
//	$NOHUP_RUN_HOME/inbox/<session>.jsonl   一行一个事件，追加写
//	$NOHUP_RUN_HOME/inbox/consumed/          取走后移到这里，取用即消费
//
// harness 在**轮次开始**和**工具边界**各取一次，拼成 <background_task> 注入，
// 然后把文件移走 —— 不需要回执。与 shell-tool / pi-shell-tool 的 core/notify.py
// 同一套契约（同一份文件格式，四个实现共享）。
//
// 事件行（只报终态）：
//
//	{"v":1,"id":"n2026...","name":"build","state":"finished","exit_code":0,
//	 "elapsed":183.2,"timed_out":false,"log":".../output.log","message":"渲染好的正文"}
//
// message 是技能侧渲染的结果正文（默认「状态+退出码+耗时+日志尾部」，也允许模型
// 在 run 时自己给模板）。有就整段照搬，没有才退回「给日志路径让模型自己拉」。
package notify

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// MaxEvents 一次最多注入多少条，剩下的留给下一轮，避免刷屏
	MaxEvents = 20
	// maxBytes 单个 inbox 文件的读取上限，防跑飞
	maxBytes = 256 << 10
)

// Event 是 inbox 里的一行。字段与 Python 侧一一对应，缺字段不报错。
type Event struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	State    string   `json:"state"`
	ExitCode *int     `json:"exit_code"`
	Elapsed  *float64 `json:"elapsed"`
	TimedOut bool     `json:"timed_out"`
	Log      string   `json:"log"`
	Error    string   `json:"error"`
	Message  string   `json:"message"`
}

// inboxDir 跟随 NOHUP_RUN_HOME，与技能侧算出来的必须完全一致
func inboxDir() string {
	if h := os.Getenv("NOHUP_RUN_HOME"); h != "" {
		return filepath.Join(h, "inbox")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".nohup_run", "inbox")
}

// safeSID session → 文件名。规则必须与另外三处**逐字节一致**（worker 的写端、
// core/notify.py、src/notify.c 都是 ASCII 白名单）：写端宽一点、读端窄一点，
// 文件就会「明明写进去了却读不出来」，是最难查的一类错。
func safeSID(sid string) string {
	if sid == "" {
		return "_default"
	}
	var b strings.Builder
	for _, r := range sid {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			r == '_' || r == '.' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	s := []rune(b.String())
	if len(s) > 100 {
		s = s[:100]
	}
	if len(s) == 0 {
		return "_default"
	}
	return string(s)
}

func pathOf(sessionID string) string {
	dir := inboxDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, safeSID(sessionID)+".jsonl")
}

// fmtDur 秒 → 人类可读，与 nohup_run 的 _dur 同款格式
func fmtDur(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%.1fs", sec)
	}
	s := int(sec + 0.5)
	if s < 3600 {
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh%02dm", s/3600, (s%3600)/60)
}

// buildBlock 把一批事件拼成一条 <system-reminder>；只给摘要与正文
func buildBlock(evs []Event) string {
	var b strings.Builder
	b.WriteString("<system-reminder>\n<background_task>\n")
	if len(evs) > 1 {
		fmt.Fprintf(&b, "后台任务状态变化（%d 条）：\n", len(evs))
	} else {
		b.WriteString("后台任务状态变化：\n")
	}
	for _, ev := range evs {
		b.WriteString("- " + ev.ID)
		if ev.Name != "" {
			fmt.Fprintf(&b, " 「%s」", ev.Name)
		}
		state := ev.State
		if state == "" {
			state = "?"
		}
		if ev.TimedOut {
			state += "（超时）"
		}
		b.WriteString(" " + state)
		if ev.ExitCode != nil {
			fmt.Fprintf(&b, " exit=%d", *ev.ExitCode)
		}
		if ev.Elapsed != nil {
			b.WriteString(" " + fmtDur(*ev.Elapsed))
		}
		// 错误原因压在摘要行里（换行必须抹平，否则块结构被撑乱）
		if ev.Error != "" {
			msg := strings.ReplaceAll(strings.ReplaceAll(ev.Error, "\n", " "), "\r", " ")
			if r := []rune(msg); len(r) > 160 {
				msg = string(r[:160])
			}
			b.WriteString(" " + msg)
		}
		b.WriteString("\n")

		// 技能给的正文优先：那是它按自己的口径渲染好的结果
		if ev.Message != "" {
			for _, ln := range strings.Split(strings.TrimRight(ev.Message, "\n"), "\n") {
				if strings.TrimSpace(ln) == "" {
					b.WriteString("\n")
					continue
				}
				b.WriteString("    " + ln + "\n")
			}
		} else if ev.Log != "" {
			b.WriteString("  log: " + ev.Log + "\n")
		}
	}
	b.WriteString("需要日志全文就调 skill(nohup_run, {\"action\":\"log\",\"id\":\"<id>\"})；已经处理过的不必再查。\n")
	b.WriteString("</background_task>\n</system-reminder>")
	return b.String()
}

// consume 消费掉 taken 条，rest 条留在 inbox 等下一轮。
// 全取走就整文件 rename（同一分区原子）；只取一部分时先落副本再重写剩余
// —— 不能整文件 rename，那样剩下的几条也跟着丢了。
func consume(path string, taken, rest []string) {
	dir := filepath.Dir(path)
	cdir := filepath.Join(dir, "consumed")
	if err := os.MkdirAll(cdir, 0o700); err != nil {
		return
	}
	dest := filepath.Join(cdir, fmt.Sprintf("%s.%d.%s",
		filepath.Base(path), os.Getpid(), time.Now().Format("20060102-150405")))

	if len(rest) == 0 {
		if os.Rename(path, dest) == nil {
			return
		}
	}
	_ = os.WriteFile(dest, []byte(strings.Join(taken, "\n")+"\n"), 0o600)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(rest, "\n")+"\n"), 0o600); err != nil {
		return // 重写失败就保留原文件，下轮会再取一遍同一批（宁可重复也不丢）
	}
	_ = os.Rename(tmp, path)
}

// Take 取出该会话待注入的后台事件，返回 <system-reminder> 字符串；没有则空串。
// 幂等：取走即移出 inbox，同一批不会注入两次。
func Take(sessionID string) string {
	p := pathOf(sessionID)
	if p == "" {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	buf, _ := io.ReadAll(io.LimitReader(f, maxBytes))
	f.Close()
	if len(buf) == 0 {
		_ = os.Remove(p)
		return ""
	}

	var evs []Event
	var raw, rest []string
	for _, line := range strings.Split(string(buf), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.ID == "" {
			continue // 坏行跳过：一条脏数据不该让整轮挂掉
		}
		if len(evs) < MaxEvents {
			evs = append(evs, ev)
			raw = append(raw, line)
		} else {
			rest = append(rest, line)
		}
	}
	if len(evs) == 0 {
		_ = os.Remove(p)
		return ""
	}
	consume(p, raw, rest)
	return buildBlock(evs)
}

// Pending 还没消费的事件数（给状态查询用）
func Pending(sessionID string) int {
	p := pathOf(sessionID)
	if p == "" {
		return 0
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev Event
		if json.Unmarshal([]byte(line), &ev) == nil && ev.ID != "" {
			n++
		}
	}
	return n
}
