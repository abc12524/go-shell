// Package events：语义事件层（对应 core/events.py + console.emit）
//
// 服务端只输出"变化的数据"，展示格式由 Sink 自行构建：
//   - Terminal：CLI 终端模式，正文/思考流式打印，工具调用/结果打印明细
//   - Channel：API/服务端模式，事件写入 channel（SSE 转发或同步聚合）
//
// 事件字段与 Python 版协议一一对应（t=kind + 语义字段）。
package events

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// Sink 事件出口。evt["t"] 为事件类型，其余为语义字段。
type Sink interface {
	Emit(evt map[string]any)
}

// ---------- 工具函数：构造各类事件 ----------

func emit(s Sink, kind string, fields map[string]any) {
	if s == nil {
		return
	}
	evt := map[string]any{"t": kind}
	for k, v := range fields {
		evt[k] = v
	}
	s.Emit(evt)
}

// Emit 直发自定义事件（含 t 键）
func Emit(s Sink, evt map[string]any) {
	if s == nil {
		return
	}
	s.Emit(evt)
}

func Config(s Sink, keys []string) { emit(s, "config", map[string]any{"keys": keys}) }
func DB(s Sink, online bool)       { emit(s, "db", map[string]any{"online": online}) }
func Question(s Sink, text string) { emit(s, "question", map[string]any{"text": text}) }
func ReasoningHeader(s Sink)       { emit(s, "reasoning_header", map[string]any{}) }
func Continuing(s Sink, index int) { emit(s, "continuing", map[string]any{"index": index}) }

func Session(s Sink, action, sessionID string) {
	emit(s, "session", map[string]any{"action": action, "id": sessionID})
}

func Memory(s Sink, phase string, found bool) {
	emit(s, "memory", map[string]any{"phase": phase, "found": found})
}

func ToolRound(s Sink, index, local, search int) {
	emit(s, "tool_round", map[string]any{"index": index, "local": local, "search": search})
}

// Turn 本轮登记完成：id 是中途插话的目标标识（/interject 可用它指定投给哪一轮）
func Turn(s Sink, id string) {
	emit(s, "turn", map[string]any{"id": id})
}

// Handoff 交接文档生效事件（上下文压缩后新会话注入）。
func Handoff(s Sink, chars int) {
	emit(s, "handoff", map[string]any{"chars": chars})
}

// TodoChanged todo 变更语义事件：只带元数据（线程、版本、计数、变化项编号）。
func TodoChanged(s Sink, threadID string, version int, counts map[string]int, changed []int) {
	if changed == nil {
		changed = []int{}
	}
	if counts == nil {
		counts = map[string]int{}
	}
	emit(s, "todo_changed", map[string]any{
		"thread_id": threadID,
		"thread":    threadID,
		"version":   version,
		"counts":    counts,
		"changed":   changed,
	})
}

// SummaryChanged 摘要变更语义事件：只带元数据，不推送摘要全文。
func SummaryChanged(s Sink, threadID string, version int, source string, length int) {
	emit(s, "summary_changed", map[string]any{
		"thread_id": threadID,
		"thread":    threadID,
		"version":   version,
		"source":    source,
		"length":    length,
		"chars":     length,
	})
}

// Interject 一条插话已经写进上下文（客户端据此把这句并入本轮，不再另起一轮）
func Interject(s Sink, id, text, turnID string) {
	emit(s, "interject", map[string]any{"id": id, "text": text, "turn_id": turnID})
}

func ToolCall(s Sink, name string, arguments any, raw string, callID string, parseError string) {
	payload := map[string]any{"name": name, "id": callID}
	if arguments != nil {
		payload["arguments"] = arguments
	}
	if raw != "" {
		payload["raw"] = raw
	}
	if parseError != "" {
		payload["parse_error"] = parseError
	}
	emit(s, "tool_call", payload)
}

func ToolResult(s Sink, name, callID, output string, truncated, isErr bool) {
	maxLen := 2000
	full := output
	shown := full
	if len(shown) > maxLen {
		shown = shown[:maxLen]
	}
	payload := map[string]any{
		"name": name, "id": callID, "output": shown,
		"truncated": truncated || len(full) > maxLen, "error": isErr,
	}
	// 终端模式：面板按自身阈值（4000 字符/30 行）折叠，拿到完整输出
	if _, ok := s.(*Terminal); ok {
		payload["output"] = full
	}
	emit(s, "tool_result", payload)
}

func Search(s Sink, state, callID string, first bool) {
	emit(s, "search", map[string]any{"state": state, "id": callID, "first": first})
}

func Warning(s Sink, message, code string) {
	payload := map[string]any{"message": message}
	if code != "" {
		payload["code"] = code
	}
	emit(s, "warning", payload)
}

// Usage 用量统计事件
// noBalance：该服务商不提供余额（OpenCode Go），此时不显示「查询失败」
func Usage(s Sink, model string, peak bool, hit, miss, out int64, costHit, costMiss, costOut, total float64, balance, currency, symbol, period string, noBalance bool, provider string, contextUsed, contextLimit int64, contextPercent float64) {
	payload := map[string]any{
		"model": model, "peak": peak,
		"hit": float64(hit), "miss": float64(miss), "out": float64(out),
		"cost_hit": costHit, "cost_miss": costMiss, "cost_out": costOut,
		"total": total, "balance": balance, "currency": currency,
		"symbol": symbol, "period": period, "no_balance": noBalance,
		"provider": provider,
	}
	if contextLimit > 0 {
		payload["context_used"] = contextUsed
		payload["context_limit"] = contextLimit
		payload["context_percent"] = contextPercent
	}
	emit(s, "usage", payload)
}

// ---------- Channel Sink：服务端模式 ----------

// Channel 把事件推入 channel；closed 后 Emit 变为 no-op（防 panic）。
type Channel struct {
	C      chan map[string]any
	mu     sync.Mutex
	closed bool
}

func NewChannel(buf int) *Channel {
	return &Channel{C: make(chan map[string]any, buf)}
}

func (c *Channel) Emit(evt map[string]any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.C <- evt:
	default:
		// 队列满（客户端消费慢）时丢弃最旧事件，保住新事件
		select {
		case <-c.C:
		default:
		}
		select {
		case c.C <- evt:
		default:
		}
	}
}

func (c *Channel) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.C)
	}
}

// ---------- Terminal Sink：CLI 模式（rich 风格渲染） ----------

// Terminal 渲染到 stdout，复刻 Python 版 dp.py 的 rich 视觉：
//   - 正文：终端下按 ~6fps 节流重绘「当前未结算的块」（原文纯文本跟打，
//     块完成后经 glamour 渲染成 Markdown 定格）；非终端（管道/日志）增量原样透传
//   - 思考：灰阶斜体直写，不进流式区（逐段 dim 打印，没有重绘需求）
//   - 工具调用/结果：圆角面板（调用先缓存，结果到达后合并输出）
type Terminal struct {
	mu       sync.Mutex
	isTTY    bool
	width    int
	height   int // 尺寸探测失败时的回退高度（与 width 对称）
	live     *liveRegion
	lastKind string // 上一次流式输出的类型：思考→正文交接时补换行
	pending  map[string]*pendingCall
	order    []string
}

type pendingCall struct {
	label string
	parts []string
}

// liveReserve 流式区预留行数：末行常被下一轮提示占用，再留一行余量
const liveReserve = 2

// rawIdle 静默多久算一块写完：模型停顿时及时定格，不必等下一个 token
var rawIdle = func() time.Duration {
	if v := strings.TrimSpace(os.Getenv("DP_RAW_IDLE_SECONDS")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			return time.Duration(f * float64(time.Second))
		}
	}
	return 450 * time.Millisecond
}()

// liveRegion 流式渲染区：只装「当前未结算的块」。
//
// 曾经的实现是「每帧把累积全文重绘一次」：正文高于屏幕后，光标上移量被终端
// 钳制在可视区顶部，已经滚进回滚缓冲的上半段擦不掉，重绘时又打一遍——于是
// 每帧都把开头那段重新挤进 scrollback，越滚越花；开销还是 O(n²) 全量渲染。
//
// 现在分两段走，节奏不变（增量一到就跟打，不攒批）：
//   - 原文阶段：增量以纯文本放进流式区，即时可见；不做 Markdown 解析，
//     不会因为列宽/折行反复重算而左右跳动，重绘区域始终只有这一块
//   - 结算阶段：块完成（空行且不在围栏内 / 静默 rawIdle / 高于预算）时擦掉
//     原文、渲染成 Markdown 打印一次，之后成为永久输出，不再参与重绘
type liveRegion struct {
	kind      string
	buf       strings.Builder // 本块累积的全部文本（含已结算部分）
	done      int             // 已结算（永久输出）的字节偏移
	lines     int             // 当前流式区占用的显示行数（上移定位用）
	last      time.Time       // 上次重绘时间（节流）
	lastToken time.Time       // 上次收到增量的时间（静默判定）
	rawShown  bool            // 当前块是否已按原文打出（静默时才需要结算）
	budget    int             // 流式区允许的最大行数
	fence     bool            // 结算点是否落在代码块内
	fenceLang string
	quit      chan struct{}
	closeOnce sync.Once
	closed    bool // 受 t.mu 保护
	t         *Terminal
}

// termIsTerminal 供 cursor_*.go 共用的 isatty 判断
func termIsTerminal(fd int) bool { return term.IsTerminal(fd) }

// ---------- 块结算所需的小工具 ----------

// estLines 粗估文本在 width 列下占用的显示行数（空行计 1 行）。
// 只用于判断「会不会超出流式区预算」，允许有偏差；真正的折行交给 wrapBlock。
func estLines(text string, width int) int {
	if text == "" {
		return 0
	}
	if width < 1 {
		width = 1
	}
	total := 0
	for _, line := range strings.Split(text, "\n") {
		n := (dw(strings.TrimSuffix(line, "\r")) + width - 1) / width
		if n < 1 {
			n = 1
		}
		total += n
	}
	return total
}

// wrapBlock 按显示宽度把文本折成确定的行（逻辑行 == 终端显示行）。
// 原文阶段靠它算准行数：上移量必须与实际占用一致，差一行就会啃掉上方内容。
func wrapBlock(text string, width int) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		out = append(out, hardWrap(strings.TrimSuffix(line, "\r"), width)...)
	}
	return out
}

// fenceState 扫描代码围栏，返回 (是否仍处于未闭合围栏内, 围栏语言)。
// inFence/lang 是扫描前的初始状态：结算点可能落在代码块内部，此时文本里
// 第一条 ``` 是「闭合」而不是「开启」，必须带着初始状态判断。
func fenceState(text string, inFence bool, lang string) (bool, string) {
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimLeft(strings.TrimSuffix(line, "\r"), " \t")
		if !strings.HasPrefix(s, "```") {
			continue
		}
		if inFence {
			inFence, lang = false, ""
		} else {
			inFence, lang = true, strings.TrimSpace(s[3:])
		}
	}
	return inFence, lang
}

// trailingBlank 判断文本是否以空行收尾（模型写完一段的标志）
func trailingBlank(text string) bool {
	t := strings.TrimRight(text, " \t\r")
	if !strings.HasSuffix(t, "\n") {
		return false
	}
	t = t[:len(t)-1]
	i := strings.LastIndexByte(t, '\n')
	if i < 0 {
		return false
	}
	return strings.TrimRight(t[i+1:], " \t\r") == ""
}

// paraBreakEnds 返回每个空行（段落边界）之后的位置
func paraBreakEnds(text string) []int {
	var ends []int
	for i := 0; i < len(text); {
		j := strings.IndexByte(text[i:], '\n')
		if j < 0 {
			break
		}
		p := i + j + 1
		k := p
		for k < len(text) && (text[k] == ' ' || text[k] == '\t' || text[k] == '\r') {
			k++
		}
		if k < len(text) && text[k] == '\n' {
			ends = append(ends, k+1)
			i = k + 1
			continue
		}
		i = p
	}
	return ends
}

// hardCut 没有安全段边界（超长代码块 / 单段长文）时，从尾部往前按行回退切
func hardCut(text string, width, budget int) int {
	if width < 1 {
		width = 1
	}
	lines := strings.Split(text, "\n")
	offsets := make([]int, 1, len(lines)+1)
	for _, line := range lines {
		offsets = append(offsets, offsets[len(offsets)-1]+len(line)+1)
	}
	acc := 0
	for i := len(lines) - 1; i >= 0; i-- {
		n := (dw(strings.TrimSuffix(lines[i], "\r")) + width - 1) / width
		if n < 1 {
			n = 1
		}
		acc += n
		if acc > budget {
			return offsets[i+1]
		}
	}
	return 0
}

// safeCommitEnd 找出可安全提交（永久输出）的字节位置，0 表示无需提交。
// 优先在「空行 + 不在代码块内」处切：Markdown 按块渲染，段边界切分后前后
// 两段各自渲染的结果与整体一致，不会破坏表格/列表结构。找不到安全点时
// 退回按行硬切；硬切若落在代码块内部，由 settle 补闭合、下一段补开启围栏。
func safeCommitEnd(text string, width, budget int, inFence bool) int {
	if budget <= 0 || estLines(text, width) <= budget {
		return 0
	}
	state, pos := inFence, 0
	for _, end := range paraBreakEnds(text) {
		state, _ = fenceState(text[pos:end], state, "")
		pos = end
		if state {
			continue
		}
		rest := text[pos:]
		if strings.TrimSpace(rest) != "" && estLines(rest, width) <= budget {
			return pos
		}
	}
	return hardCut(text, width, budget)
}

// ---------- 流式区 ----------

func (t *Terminal) newLive() *liveRegion {
	l := &liveRegion{kind: "content", quit: make(chan struct{}), t: t}
	l.budget = t.termHeight() - liveReserve
	if l.budget < 3 {
		l.budget = 3 // 终端尺寸取不到（离屏/重定向）时也要能结算，否则永远不渲染
	}
	go l.watch()
	return l
}

// pending 返回尚未结算的部分
func (l *liveRegion) pending() string { return l.buf.String()[l.done:] }

// renderContent 结算时把一块文本渲染成最终形态。
// openFence 为真说明本段起点在代码块内部（上一段被硬切），补上开启围栏再渲染，
// 否则 Markdown 会把半截代码当普通段落、换行被吞成空格。
func (l *liveRegion) renderContent(text string, openFence bool, lang string) string {
	if openFence {
		text = "```" + lang + "\n" + text
	}
	w := l.t.streamWidth()
	out := renderBodyMarkdown(text, w)
	// glamour 对超长无空格 token（URL 等）不折行，终端会软换行，
	// 导致逻辑行数 < 显示行数、光标算术漂移啃掉上方内容。
	// 这里按显示宽度再硬折一次，保证逻辑行 == 终端显示行。
	lines := strings.Split(out, "\n")
	for i, ln := range lines {
		lines[i] = strings.Join(hardWrap(ln, w), "\n")
	}
	return strings.Join(lines, "\n")
}

// erase 把流式区擦干净，光标停回区域首行行首
func (l *liveRegion) erase() {
	if l.lines <= 0 {
		return
	}
	if up := l.lines - 1; up > 0 {
		fmt.Fprintf(os.Stdout, "\x1b[%dA", up)
	}
	fmt.Fprint(os.Stdout, "\r\x1b[J")
	l.lines = 0
}

// drawRaw 以纯文本重绘当前未结算块
func (l *liveRegion) drawRaw() {
	text := strings.TrimRight(l.pending(), "\n")
	if text == "" {
		l.erase()
		return
	}
	lines := wrapBlock(text, l.t.streamWidth())
	l.erase()
	fmt.Print(strings.Join(lines, "\n"))
	l.lines = len(lines)
}

// settle 把一段已完成的文本渲染成永久输出（先擦掉原文，避免叠加）
func (l *liveRegion) settle(part string) {
	l.erase()
	open, lang := l.fence, l.fenceLang
	endFence, endLang := fenceState(part, open, lang)
	body := strings.TrimRight(part, "\n")
	if endFence {
		// 切点落在代码块内部：这一半补闭合围栏，下一半由 renderContent 补开启
		body += "\n```"
	}
	if strings.TrimSpace(body) != "" {
		if out := strings.TrimRight(l.renderContent(body, open, lang), "\n"); out != "" {
			fmt.Print(out)
			fmt.Print("\n")
			// 块尾空行被 TrimRight 掉了，补一记，保持段间距与整篇渲染一致
			if !endFence && trailingBlank(part) {
				fmt.Print("\n")
			}
		}
	}
	l.fence = endFence
	if endFence {
		l.fenceLang = endLang
	} else {
		l.fenceLang = ""
	}
	l.done += len(part)
}

// blockDone 块是否结束：结尾是空行，且没停在代码围栏内
func (l *liveRegion) blockDone(block string) bool {
	if strings.TrimSpace(block) == "" {
		return false
	}
	if in, _ := fenceState(block, l.fence, l.fenceLang); in {
		return false
	}
	return trailingBlank(block)
}

// flush 重绘一次：未完成的块继续以原文跟打，完成的块结算成渲染结果
func (l *liveRegion) flush(force bool) {
	block := l.pending()
	if block == "" {
		return
	}
	// 终端可能被 resize：预算跟着当前屏高走，否则上移量会超出可视区被钳制
	if h := l.t.termHeight() - liveReserve; h >= 3 {
		l.budget = h
	}
	width := l.t.streamWidth()
	overflow := estLines(block, width) > l.budget
	done := force || l.blockDone(block)
	if done || overflow {
		cut := len(block)
		if overflow && !done {
			// 单块本身高于屏幕：退到安全切点，保证重绘区域不超屏
			if safe := safeCommitEnd(block, width, l.budget, l.fence); safe > 0 {
				cut = safe
			}
		}
		l.settle(block[:cut])
		if l.pending() != "" {
			l.drawRaw()
		}
	} else {
		l.drawRaw()
	}
	l.last = time.Now()
	l.rawShown = true
}

func (l *liveRegion) feed(delta string) {
	l.buf.WriteString(delta)
	l.lastToken = time.Now()
	// 节流：~6fps，与原版一致，避免逐 token 重绘闪烁
	if time.Since(l.last) < time.Second/6 {
		return
	}
	l.flush(false)
}

// watch 静默看门狗：模型停顿时结算当前块，不必等下一个 token 才渲染
func (l *liveRegion) watch() {
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-l.quit:
			return
		case <-ticker.C:
		}
		l.t.mu.Lock()
		if l.closed || l.t.live != l {
			l.t.mu.Unlock()
			return
		}
		if l.rawShown && time.Since(l.lastToken) >= rawIdle {
			l.flush(true)
		}
		l.t.mu.Unlock()
	}
}

// stop 停掉看门狗并标记关闭（调用方需持有 t.mu）
func (l *liveRegion) stop() {
	l.closeOnce.Do(func() { close(l.quit) })
	l.closed = true
}

func NewTerminal() *Terminal {
	t := &Terminal{pending: map[string]*pendingCall{}}
	t.isTTY = ColorEnabled() // 单一来源：惰性检测并置位 colorEnabled
	t.width = 80
	if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
		t.width = w
		t.height = h
	}
	return t
}

func (t *Terminal) termWidth() int {
	if w, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
		return w
	}
	return t.width
}

func (t *Terminal) streamWidth() int {
	w := t.termWidth()
	if w > 10 {
		return w - 1
	}
	return w
}

func (t *Terminal) termHeight() int {
	if _, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && h > 0 {
		return h
	}
	if t.height > 0 {
		return t.height
	}
	return 24
}

// pickPanelWidth 只有一个宽度阶梯：基准档 = min(终端宽, 88)，下限 24；
// 内容（表格）在基准档放不下时跳到终端宽这一档。没有中间值。
func pickPanelWidth(termW, contentW int) int {
	base := termW
	if base > 88 {
		base = 88
	}
	if base < 24 {
		base = 24
	}
	if contentW > 0 && contentW+5 > base && termW > base {
		return termW // 第二档：拉满终端宽，表格才不至于被压成竖条
	}
	return base
}

// panelWidth 面板基准宽度 = min(终端宽, 88)，下限 24。
// 行宽 = width-1，留 1 列规避 conpty 的满行换行。宽终端上停在 88，
// 而不是把面板拉满整屏。
func (t *Terminal) panelWidth() int {
	return pickPanelWidth(t.termWidth(), 0)
}

// panelWidthFor contentW 是内容不被压缩所需的渲染宽度（目前只按表格算，
// 正文按宽度折行即可）。放得下基准档就用基准档，放不下才拉满终端宽。
func (t *Terminal) panelWidthFor(contentW int) int {
	return pickPanelWidth(t.termWidth(), contentW)
}

func (t *Terminal) callKey(id, name string) string {
	if id != "" {
		return id
	}
	return "::" + name + "::"
}

// stream 正文/思考增量：切换类型时先定格旧 Live 区
func (t *Terminal) stream(kind, delta string) {
	if delta == "" {
		return
	}
	// 思考结束、正文开始的交接处补一个换行：思考是直写、不进 live 区，
	// 不补的话正文会粘在思考最后一行后面（LiteLLM 的 reasoning.summary 尤其明显）
	if kind == "content" && t.lastKind == "reasoning" {
		os.Stdout.WriteString("\n")
	}
	t.lastKind = kind
	if !t.isTTY {
		os.Stdout.WriteString(delta)
		return
	}
	// 思考过程不走 live 区：逐段 dim 直写。live 区的定格/重绘按行数上移，
	// 切正文时会把刚打印的思考块覆盖掉（实测只剩半行残片）
	if kind == "reasoning" {
		t.stopLive()
		fmt.Fprint(os.Stdout, sty(stThink, delta))
		return
	}
	if t.live == nil || t.live.kind != kind {
		t.stopLive()
		t.live = t.newLive()
	}
	t.live.feed(delta)
}

// ensureLine 思考直写没有结尾换行，接下一段输出前补齐。调用方需持有 t.mu。
func (t *Terminal) ensureLine() {
	if t.lastKind == "reasoning" {
		os.Stdout.WriteString("\n")
		t.lastKind = ""
	}
}

// stopLive 定格当前流式区：剩余未结算的块渲染一次，成为永久输出。
// 调用方需持有 t.mu。
func (t *Terminal) stopLive() {
	if t.live == nil {
		return
	}
	l := t.live
	t.live = nil
	l.stop()
	if !t.isTTY {
		return
	}
	l.flush(true)
	l.erase() // 兜底：flush 已清空区域，这里只防计数漂移留下残行
}

func (t *Terminal) cacheCall(id, name string, pc *pendingCall) {
	key := t.callKey(id, name)
	t.pending[key] = pc
	t.order = append(t.order, key)
}

func (t *Terminal) popCall(id, name string) *pendingCall {
	key := t.callKey(id, name)
	pc := t.pending[key]
	delete(t.pending, key)
	for i, k := range t.order {
		if k == key {
			t.order = append(t.order[:i], t.order[i+1:]...)
			break
		}
	}
	return pc
}

// flushPending 结果一直没到（执行被中断）时兜底输出，避免调用信息丢失。
// 按调用发生的先后输出：此前从队尾逐个弹出，被打断时补打的面板是倒序的。
func (t *Terminal) flushPending() {
	for _, key := range t.order {
		pc := t.pending[key]
		delete(t.pending, key)
		if pc == nil {
			continue
		}
		fmt.Println()
		fmt.Println(drawPanel(pc.parts, pc.label, "", false, t.panelWidth()))
	}
	t.order = nil
}

// unwrapArguments 拆掉 {skill: x, arguments: {...}} 外层信封，直接展示真正参数
func unwrapArguments(arguments any) any {
	d, ok := arguments.(map[string]any)
	if !ok || len(d) > 2 {
		return arguments
	}
	for _, key := range []string{"arguments", "args", "parameters", "params"} {
		inner, ok := d[key].(map[string]any)
		if !ok || len(inner) == 0 {
			continue
		}
		rest := map[string]any{}
		for k, v := range d {
			if k != key && k != "skill" && k != "tool" && k != "name" {
				rest[k] = v
			}
		}
		for k, v := range inner {
			rest[k] = v
		}
		return rest
	}
	return arguments
}

// callLabel 框标题：`工具名` 或 `工具名 · 目标`
func callLabel(name string, arguments any) string {
	if d, ok := arguments.(map[string]any); ok {
		for _, key := range []string{"skill", "tool", "host"} {
			if v, ok := d[key].(string); ok && v != "" && v != name {
				return name + " · " + v
			}
		}
	}
	return name
}

func (t *Terminal) Emit(evt map[string]any) {
	kind, _ := evt["t"].(string)
	t.mu.Lock()
	defer t.mu.Unlock()
	// 思考是直写、不带结尾换行：后面接别的板块（工具框、用量、会话提示）前先补换行，
	// 否则会粘在思考最后一行后面
	if kind != "reasoning" && kind != "content" {
		t.ensureLine()
	}
	switch kind {
	case "content":
		delta, _ := evt["content"].(string)
		t.stream("content", delta)
	case "reasoning":
		delta, _ := evt["content"].(string)
		t.stream("reasoning", delta)
	case "tool_call":
		t.stopLive()
		name, _ := evt["name"].(string)
		id, _ := evt["id"].(string)
		perr, _ := evt["parse_error"].(string)
		raw, _ := evt["raw"].(string)
		args, hasArgs := evt["arguments"]
		var parts []string
		if perr != "" {
			parts = append(parts, sty(stErr, "参数解析失败："+perr))
		}
		if hasArgs && args != nil {
			parts = append(parts, jsonView(unwrapArguments(args), callMaxChars, callMaxLines, 5, callJSONLimit, "参数 ")...)
		} else if raw != "" {
			parts = append(parts, textView(raw, callTextLimit, callMaxLines, "参数 ")...)
		} else {
			parts = append(parts, sty(stMuted, "（无参数）"))
		}
		t.cacheCall(id, name, &pendingCall{label: callLabel(name, args), parts: parts})
	case "tool_result":
		t.stopLive()
		name, _ := evt["name"].(string)
		id, _ := evt["id"].(string)
		output, _ := evt["output"].(string)
		isErr, _ := evt["error"].(bool)
		pc := t.popCall(id, name)
		label, parts := name, []string{}
		if pc != nil {
			label, parts = pc.label, pc.parts
		}
		var env map[string]any
		_ = json.Unmarshal([]byte(output), &env)
		result := env["result"]
		rendered := false
		if !isErr {
			if d, ok := result.(map[string]any); ok {
				if _, ok := d["diff"].(string); ok {
					// script 类写动作：一行摘要 + 彩色 diff
					parts = append(parts, sty(stSection, "变更"))
					parts = append(parts, diffParts(d, resultDiffMax)...)
					rendered = true
				}
			}
		}
		panelW := t.panelWidth()
		if !rendered {
			if isErr {
				parts = append(parts, sty(stErr, "错误"))
			} else {
				parts = append(parts, sty(stSection, "结果"))
			}
			// 内容宽（表格自然宽）超过基准档时，面板放宽到终端宽这一档
			panelW = t.panelWidthFor(payloadContentWidth(output))
			// 内宽 = 面板宽 - 5（│ + 空格 + 内容 + 空格 + │）。这里原为 -4，
			// 渲染出的一行比框内宽多 1 列，随后被 hardWrap 再折一次，表格行当场断裂。
			parts = append(parts, payloadParts(output, resultMaxLines, resultMaxChars, panelW-5)...)
		}
		sub := "✓ 完成"
		if isErr {
			sub = "✗ 失败"
		}
		fmt.Println()
		fmt.Println(drawPanel(parts, label, sub, isErr, panelW))
	case "tool_round":
		// 上一轮若有调用没等到结果，先兜底打出来（与原版一致，不打印轮次分隔线）
		t.stopLive()
		t.flushPending()
	case "search":
		t.stopLive()
		state, _ := evt["state"].(string)
		id, _ := evt["id"].(string)
		first, _ := evt["first"].(bool)
		if state == "call" {
			if first {
				fmt.Println()
				fmt.Println("  " + sty(stAccent, "▸ 服务端搜索"))
			}
			fmt.Println("    " + sty(stMuted, "·") + " " + sty(stMuted, "发起") + " " + sty(stKey, id))
		} else {
			fmt.Println("    " + sty(stMuted, "· 状态 "+state))
		}
	case "warning":
		msg, _ := evt["message"].(string)
		fmt.Println("  " + sty(stWarn, "⚠ "+msg))
	case "interject":
		// 插话落地：先把流式区定格，再单独一行说明"这句话已经进上下文了"
		t.stopLive()
		text, _ := evt["text"].(string)
		fmt.Println("  " + sty(stAccent, "▸ 已插入") + sty(stMuted, "（本轮改道，不另起一轮）"))
		fmt.Println("    " + sty(stMuted, "›") + " " + sty(stBold, text))
	case "handoff":
		chars, _ := evt["chars"].(float64)
		fmt.Println("  " + sty(stOk, "▸ 已载入交接文档") + sty(stMuted, fmt.Sprintf("（%d 字符，已新开会话继续）", int(chars))))
	case "todo_changed", "summary_changed":
		// 终端静默：仅作为语义事件供服务端/客户端透传
	case "config":
		keys, _ := evt["keys"].([]any)
		names := make([]string, 0, len(keys))
		for _, k := range keys {
			if s, ok := k.(string); ok {
				names = append(names, s)
			}
		}
		fmt.Println("  " + sty(stOk, "▸ 已更新 .env："+strings.Join(names, "、")))
	case "usage":
		t.stopLive()
		t.flushPending()
		fmt.Println(renderUsageBlock(evt))
	case "error":
		t.stopLive()
		t.flushPending()
		msg, _ := evt["error"].(string)
		fmt.Println("  " + sty(stErr, "✗ "+msg))
	}
}

// Flush 收尾：定格流式区
func (t *Terminal) Flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopLive()
	t.ensureLine()
}
