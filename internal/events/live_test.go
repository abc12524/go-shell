package events

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// ---------- 极简终端回放 ----------
//
// 只实现流式区用到的几个控制序列：CUU（上移）、CR、ED（清到屏尾）、LF。
// 目的不是复刻终端，而是判断「滚出屏幕的行是否被重复打印」——这正是全帧
// 重绘的病根：帧高于屏幕后光标上移被钳制，上半段被反复挤进回滚缓冲。
// 折行由 hardWrap 输出里的 \n 决定，所以按 rune 逐格放即可与上移量对齐。

type vtScreen struct {
	w, h   int
	grid   [][]rune
	cy, cx int
	hist   []string
}

func newVTScreen(w, h int) *vtScreen {
	g := make([][]rune, h)
	for i := range g {
		g[i] = make([]rune, w)
		for j := range g[i] {
			g[i][j] = ' '
		}
	}
	return &vtScreen{w: w, h: h, grid: g}
}

func (s *vtScreen) scroll() {
	s.hist = append(s.hist, strings.TrimRight(string(s.grid[0]), " "))
	copy(s.grid, s.grid[1:])
	last := make([]rune, s.w)
	for i := range last {
		last[i] = ' '
	}
	s.grid[s.h-1] = last
	s.cy = s.h - 1
}

func (s *vtScreen) put(r rune) {
	if s.cx >= s.w {
		s.cx = 0
		s.cy++
		if s.cy >= s.h {
			s.scroll()
		}
	}
	s.grid[s.cy][s.cx] = r
	s.cx++
}

func (s *vtScreen) csi(body string, cmd byte) {
	n := 0
	if body != "" {
		n, _ = strconv.Atoi(body)
	}
	switch cmd {
	case 'A': // 光标上移
		if n < 1 {
			n = 1
		}
		if s.cy -= n; s.cy < 0 {
			s.cy = 0
		}
	case 'J': // 清屏（0 = 光标到屏尾）
		for x := s.cx; x < s.w; x++ {
			s.grid[s.cy][x] = ' '
		}
		for y := s.cy + 1; y < s.h; y++ {
			for x := 0; x < s.w; x++ {
				s.grid[y][x] = ' '
			}
		}
	}
}

func (s *vtScreen) feed(chunk string) {
	for i := 0; i < len(chunk); {
		if chunk[i] == 0x1b {
			j := i + 1
			if j < len(chunk) && chunk[j] == '[' {
				j++
				for j < len(chunk) && !(chunk[j] >= 0x40 && chunk[j] <= 0x7e) {
					j++
				}
				if j < len(chunk) {
					s.csi(chunk[i+2:j], chunk[j])
					j++
				}
				i = j
				continue
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(chunk[i:])
		switch r {
		case '\r':
			s.cx = 0
		case '\n':
			s.cy++
			s.cx = 0
			if s.cy >= s.h {
				s.scroll()
			}
		default:
			s.put(r)
		}
		i += size
	}
}

// text 返回回滚缓冲 + 当前屏幕里的非空行
func (s *vtScreen) text() []string {
	var out []string
	for _, l := range s.hist {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	for _, row := range s.grid {
		if l := strings.TrimRight(string(row), " "); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// ---------- 纯函数 ----------

func TestEstLines(t *testing.T) {
	cases := []struct {
		text  string
		width int
		want  int
	}{
		{"", 10, 0},
		{"abc", 10, 1},
		{"aaaaaaaaaaaa", 10, 2},
		{"a\nb", 10, 2},
		{"\n\n", 10, 3},
		{"中文中文中文", 10, 2}, // 6 个全角字符 = 12 列
	}
	for _, c := range cases {
		if got := estLines(c.text, c.width); got != c.want {
			t.Errorf("estLines(%q, %d) = %d, want %d", c.text, c.width, got, c.want)
		}
	}
}

func TestFenceState(t *testing.T) {
	if in, lang := fenceState("```go\nx := 1\n", false, ""); !in || lang != "go" {
		t.Fatalf("开启围栏识别失败: in=%v lang=%q", in, lang)
	}
	// 带着「已在围栏内」的初始状态扫描：第一条 ``` 是闭合
	if in, _ := fenceState("```\n", true, "go"); in {
		t.Fatal("闭合围栏未识别")
	}
	if in, _ := fenceState("普通段落\n\n", false, ""); in {
		t.Fatal("无围栏时误判")
	}
}

func TestTrailingBlank(t *testing.T) {
	cases := map[string]bool{
		"a\n\n":     true,
		"a\n  \n":   true,
		"a\nb\n":    false,
		"a":         false,
		"a\n\nb":    false,
		"\n\n":      true,
		"a\r\n\r\n": true,
	}
	for text, want := range cases {
		if got := trailingBlank(text); got != want {
			t.Errorf("trailingBlank(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestSafeCommitEndSkipsFence(t *testing.T) {
	text := "段落一\n\n" + "```go\n" + strings.Repeat("codeLine()\n", 30) + "```\n\n" + "段落二\n\n"
	cut := safeCommitEnd(text, 40, 5, false)
	if cut <= 0 || cut >= len(text) {
		t.Fatalf("切点异常: %d（总长 %d）", cut, len(text))
	}
	if in, _ := fenceState(text[:cut], false, ""); in {
		t.Fatalf("切点落在代码块内部: %d", cut)
	}
	if n := estLines(text[cut:], 40); n > 5 {
		t.Fatalf("剩余部分 %d 行，超出预算 5", n)
	}
}

func TestHardCutWithinBudget(t *testing.T) {
	text := strings.Repeat("一行内容\n", 50) // 没有任何空行，只能硬切
	cut := hardCut(text, 40, 5)
	if cut <= 0 || cut >= len(text) {
		t.Fatalf("硬切点异常: %d（总长 %d）", cut, len(text))
	}
	if n := estLines(text[cut:], 40); n > 5 {
		t.Fatalf("剩余部分 %d 行，超出预算 5", n)
	}
}

// ---------- 端到端：滚出屏幕的行不该重复 ----------

func newTestTerminal(w, h int) *Terminal {
	colorEnabled = false // 结算按纯文本渲染，行内容与原文一致，便于比对
	return &Terminal{isTTY: true, width: w, height: h, pending: map[string]*pendingCall{}}
}

func TestStreamSettlesWithoutRepeat(t *testing.T) {
	const (
		w, h = 60, 12 // 小屏：旧实现在这里必然把上半段反复挤进回滚缓冲
		rows = 40
	)
	var doc strings.Builder
	for i := 1; i <= rows; i++ {
		fmt.Fprintf(&doc, "L%02d 这一段会一直变长的流式输出，用来验证重绘不会重复打印 %s\n",
			i, strings.Repeat("字", 20))
		if i%4 == 0 {
			doc.WriteString("\n") // 段落边界：正常结算点
		}
	}
	text := doc.String()

	term := newTestTerminal(w, h)

	old := os.Stdout
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = pw
	collected := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(pr)
		collected <- string(b)
	}()

	// 逐 8 字节喂入，模拟 token 流；sleep 让 6fps 节流有时间落下多帧
	for i := 0; i < len(text); i += 8 {
		end := i + 8
		if end > len(text) {
			end = len(text)
		}
		term.Emit(map[string]any{"t": "content", "content": text[i:end]})
		time.Sleep(3 * time.Millisecond)
	}
	term.Flush()

	pw.Close()
	os.Stdout = old
	out := <-collected

	vt := newVTScreen(w, h)
	vt.feed(out)
	joined := strings.Join(vt.text(), "\n")

	for i := 1; i <= rows; i++ {
		mark := fmt.Sprintf("L%02d", i)
		if n := strings.Count(joined, mark); n != 1 {
			t.Fatalf("%s 在最终画面上出现 %d 次（应为 1 次）\n---- 画面 ----\n%s",
				mark, n, joined)
		}
	}
}

// 硬切落在代码块内部时，前后两段要各自补围栏，代码不能被并成一段
func TestStreamSplitsFenceAcrossSettles(t *testing.T) {
	const (
		w, h = 60, 10
	)
	var doc strings.Builder
	doc.WriteString("```go\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&doc, "line%02d := %d\n", i, i)
	}
	doc.WriteString("```\n\n结尾段落\n\n")
	text := doc.String()

	term := newTestTerminal(w, h)
	old := os.Stdout
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = pw
	collected := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(pr)
		collected <- string(b)
	}()

	for i := 0; i < len(text); i += 8 {
		end := i + 8
		if end > len(text) {
			end = len(text)
		}
		term.Emit(map[string]any{"t": "content", "content": text[i:end]})
		time.Sleep(2 * time.Millisecond)
	}
	term.Flush()

	pw.Close()
	os.Stdout = old
	out := <-collected

	vt := newVTScreen(w, h)
	vt.feed(out)
	joined := strings.Join(vt.text(), "\n")

	for i := 0; i < 30; i++ {
		mark := fmt.Sprintf("line%02d", i)
		if n := strings.Count(joined, mark); n != 1 {
			t.Fatalf("%s 出现 %d 次（应为 1 次）\n---- 画面 ----\n%s", mark, n, joined)
		}
	}
	if !strings.Contains(joined, "结尾段落") {
		t.Fatalf("围栏后的段落丢失\n---- 画面 ----\n%s", joined)
	}
}
