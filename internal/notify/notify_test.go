package notify

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seed 在临时 NOHUP_RUN_HOME 下造一个收件箱文件
func seed(t *testing.T, sid, content string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("NOHUP_RUN_HOME", dir)
	in := filepath.Join(dir, "inbox")
	if err := os.MkdirAll(in, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(in, safeSID(sid)+".jsonl")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTakeEmpty(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NOHUP_RUN_HOME", dir)
	if got := Take("nobody"); got != "" {
		t.Fatalf("没有收件箱应返回空，得到 %q", got)
	}
}

func TestTakeBasic(t *testing.T) {
	p := seed(t, "s1", `{"v":1,"id":"naaa","name":"build","state":"finished","exit_code":0,"elapsed":183.2,"log":"/x/output.log"}`+"\n")
	block := Take("s1")
	if block == "" {
		t.Fatal("应注入，却返回空")
	}
	for _, want := range []string{"<background_task>", "naaa", "「build」", "finished", "exit=0", "3m03s", "log: /x/output.log"} {
		if !strings.Contains(block, want) {
			t.Errorf("块里缺 %q\n%s", want, block)
		}
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Error("取走后源文件应被移出")
	}
	if got := Take("s1"); got != "" {
		t.Errorf("第二次应取不到，得到 %q", got)
	}
}

func TestTakePartialKeepsRest(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 25; i++ {
		b.WriteString(fmt.Sprintf(`{"id":"j%02d","state":"finished","exit_code":0}`, i) + "\n")
	}
	seed(t, "s2", b.String())

	first := Take("s2")
	if got := strings.Count(first, "\n- j"); got != MaxEvents {
		t.Errorf("首批应 %d 条，得到 %d", MaxEvents, got)
	}
	if pending := Pending("s2"); pending != 5 {
		t.Errorf("应剩 5 条，得到 %d", pending)
	}
	second := Take("s2")
	if second == "" {
		t.Fatal("第二批不该为空")
	}
	if pending := Pending("s2"); pending != 0 {
		t.Errorf("应清空，剩 %d", pending)
	}
}

func TestTakeBadLines(t *testing.T) {
	seed(t, "s3", "not json at all\n"+
		`{"id":"nbbb","state":"failed","exit_code":2,"error":"boom\nline2"}`+"\n")
	block := Take("s3")
	if block == "" {
		t.Fatal("坏行不该把整批吞掉")
	}
	if !strings.Contains(block, "nbbb") || !strings.Contains(block, "failed") {
		t.Errorf("好行丢了\n%s", block)
	}
	if strings.Contains(block, "not json") {
		t.Errorf("坏行漏进来了\n%s", block)
	}
	// error 里的换行必须压平，否则块结构会被撑乱
	if !strings.Contains(block, "boom line2") {
		t.Errorf("error 换行没压平\n%s", block)
	}
}

func TestMessageWins(t *testing.T) {
	seed(t, "s4", `{"id":"nmmm","state":"finished","exit_code":0,`+
		`"message":"finished（exit=0，耗时 1.2s）\n日志尾部：\nline-A\nline-B",`+
		`"log":"/should/not/appear.log"}`+"\n")
	block := Take("s4")
	for _, want := range []string{"line-A", "line-B", "    日志尾部："} {
		if !strings.Contains(block, want) {
			t.Errorf("正文没进块：缺 %q\n%s", want, block)
		}
	}
	if strings.Contains(block, "/should/not/appear.log") {
		t.Errorf("有 message 时不该再输出 log 路径\n%s", block)
	}
}

func TestTimedOutAndError(t *testing.T) {
	seed(t, "s5", `{"id":"nto","state":"timeout","timed_out":true,"exit_code":null}`+"\n")
	block := Take("s5")
	if !strings.Contains(block, "（超时）") {
		t.Errorf("超时标记丢了\n%s", block)
	}
	if strings.Contains(block, "exit=") {
		t.Errorf("exit_code 为 null 时不该输出 exit=\n%s", block)
	}
}

func TestSafeSID(t *testing.T) {
	cases := map[string]string{
		"":            "_default",
		"abc-123_x.y": "abc-123_x.y",
		"a/b\\c:d":    "a_b_c_d",
		"中文会话":        "____",
	}
	for in, want := range cases {
		if got := safeSID(in); got != want {
			t.Errorf("safeSID(%q) = %q，期望 %q", in, got, want)
		}
	}
	if got := safeSID(strings.Repeat("a", 200)); len([]rune(got)) != 100 {
		t.Errorf("应截断到 100，得到 %d", len([]rune(got)))
	}
}

func TestFmtDur(t *testing.T) {
	cases := map[float64]string{
		0.4:   "0.4s",
		59.9:  "59.9s",
		183.2: "3m03s",
		3600:  "1h00m",
	}
	for in, want := range cases {
		if got := fmtDur(in); got != want {
			t.Errorf("fmtDur(%v) = %q，期望 %q", in, got, want)
		}
	}
}
