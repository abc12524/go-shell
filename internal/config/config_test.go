package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAccessKeyGate(t *testing.T) {
	old := AccessKey
	t.Cleanup(func() { AccessKey = old })

	cases := []struct {
		name    string
		key     string
		given   string
		enabled bool
		short   bool
		ok      bool
	}{
		{"未配置：不校验", "", "", false, false, true},
		{"未配置：随便带也放行", "", "whatever", false, false, true},
		{"太短：视为未配置", "1234567", "1234567", false, true, true},
		{"短一位且不符：也放行（没生效）", "1234567", "7654321", false, true, true},
		{"刚好 8 位：生效", "12345678", "12345678", true, false, true},
		{"超过 8 位：照常生效", "FCiwP3Ym9z", "FCiwP3Ym9z", true, false, true},
		{"很长也生效", "a-very-long-access-code-2026", "a-very-long-access-code-2026", true, false, true},
		{"8 位且首尾空白", "FCiwP3Ym", " FCiwP3Ym ", true, false, true},
		{"8 位但不符", "FCiwP3Ym", "FCiwP3Yn", true, false, false},
		{"8 位但为空", "FCiwP3Ym", "", true, false, false},
		{"8 位但小写化", "FCiwP3Ym", "fciwp3ym", true, false, false},
		{"长码只对前缀", "FCiwP3Ym9z", "FCiwP3Ym", true, false, false},
		{"中文 8 个字符：生效", "访问验证码八个字", "访问验证码八个字", true, false, true},
		{"中文 4 个字符（12 字节）：按字符算仍太短", "访问验证", "访问验证", false, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			AccessKey = c.key
			if got := AccessKeyEnabled(); got != c.enabled {
				t.Fatalf("AccessKeyEnabled()=%v，期望 %v", got, c.enabled)
			}
			if got := AccessKeyTooShort(); got != c.short {
				t.Fatalf("AccessKeyTooShort()=%v，期望 %v", got, c.short)
			}
			if got := CheckAccessKey(c.given); got != c.ok {
				t.Fatalf("CheckAccessKey(%q)=%v，期望 %v", c.given, got, c.ok)
			}
		})
	}
}

func TestParseExtraHeaders(t *testing.T) {
	got := ParseExtraHeaders(" x-a = 1 ; x-b=2, x-c = k=v ")
	want := map[string]string{"x-a": "1", "x-b": "2", "x-c": "k=v"}
	if len(got) != len(want) {
		t.Fatalf("got=%v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("headers[%s]=%q，期望 %q", k, got[k], v)
		}
	}
	if got := ParseExtraHeaders("noise,x-empty="); got["x-empty"] != "" || len(got) != 1 {
		t.Fatalf("空值应保留为删除标记：%v", got)
	}
	if got := ParseExtraHeaders(""); len(got) != 0 {
		t.Fatalf("空输入应为空 map：%v", got)
	}
}

func TestAccessKeyMinLen(t *testing.T) {
	if AccessKeyMinLen != 8 {
		t.Fatalf("最低 %d 位，实际 %d", AccessKeyMinLen, AccessKeyMinLen)
	}
}

func TestVenvPythonLayouts(t *testing.T) {
	dir := t.TempDir()
	if got := venvPython(dir); got != "" {
		t.Fatalf("空目录不该认出解释器，实际 %q", got)
	}
	if got := venvPython(""); got != "" {
		t.Fatalf("空路径应返回空，实际 %q", got)
	}

	posix := filepath.Join(dir, "bin", "python3")
	if err := os.MkdirAll(filepath.Dir(posix), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(posix, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := venvPython(dir); got != posix {
		t.Fatalf("应认出 POSIX 布局 %q，实际 %q", posix, got)
	}

	// Windows 布局也认，但 POSIX 的 bin/python3 优先（WSL 挂载家目录时两套并存）
	win := filepath.Join(dir, "Scripts", "python.exe")
	if err := os.MkdirAll(filepath.Dir(win), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(win, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := venvPython(dir); got != posix {
		t.Fatalf("两套布局并存时应优先 POSIX，实际 %q", got)
	}
}

func TestSetConfigLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.config")
	orig := "# 注释\nPYTHON_BIN=python3\n# PYTHON_BIN=被注释掉的\nDEEPSEEK_MODEL=x\n"
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := setConfigLine(path, "PYTHON_BIN", "/home/u/.venv/bin/python3"); err != nil {
		t.Fatal(err)
	}
	if err := setConfigLine(path, "GO_SHELL_VENV", "/tmp/v"); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "# 注释\nPYTHON_BIN=/home/u/.venv/bin/python3\n# PYTHON_BIN=被注释掉的\nDEEPSEEK_MODEL=x\nGO_SHELL_VENV=/tmp/v\n"
	if string(got) != want {
		t.Fatalf("回填结果不符：\n得到 %q\n期望 %q", got, want)
	}
}

func TestInferProviderCommandCode(t *testing.T) {
	if got := InferProvider("https://api.commandcode.ai/provider/v1"); got != "commandcode" {
		t.Fatalf("commandcode base_url: got %q", got)
	}
	if got := InferProvider("https://opencode.ai/zen/go/v1"); got != "opencode-go" {
		t.Fatalf("opencode go base_url: got %q", got)
	}
}
