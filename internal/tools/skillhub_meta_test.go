package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go-shell/internal/config"
)

func TestBlobSHA(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"},
		{"hello\n", "ce013625030ba8dba906f756967f9e9ca394464a"},
	}
	for _, c := range cases {
		if got := blobSHA([]byte(c.in)); got != c.want {
			t.Fatalf("blobSHA(%q)=%s，期望 %s", c.in, got, c.want)
		}
	}
}

func TestIsLocalConf(t *testing.T) {
	cases := map[string]bool{
		"config.json":         true,
		"sub/config.json":     true,
		"foo.conf":            true,
		"config.example.json": false,
		"skill.py":            false,
	}
	for rel, want := range cases {
		if got := isLocalConf(rel); got != want {
			t.Fatalf("isLocalConf(%q)=%v，期望 %v", rel, got, want)
		}
	}
}

func TestHubMetaRoundTrip(t *testing.T) {
	oldDir := skillDir
	oldRepo, oldBranch := config.SkillHubRepo, config.SkillHubBranch
	defer func() {
		skillDir = oldDir
		config.SkillHubRepo, config.SkillHubBranch = oldRepo, oldBranch
	}()
	skillDir = t.TempDir()
	config.SkillHubRepo, config.SkillHubBranch = "t/r", "main"
	dest := filepath.Join(skillDir, "demo")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := map[string]any{"name": "demo", "version": "1.0.0"}
	writeHubMeta(dest, "demo", entry, map[string]string{"skill.py": "abc"})
	meta := ReadHubMeta("demo")
	if meta == nil {
		t.Fatal("ReadHubMeta 返回 nil")
	}
	if meta.Version != "1.0.0" || meta.Repo != "t/r" || meta.Branch != "main" ||
		meta.Files["skill.py"] != "abc" {
		t.Fatalf("元数据不符合预期：%+v", meta)
	}
}

func TestCheckUpdateSkipsUnchangedAndFlagsChanges(t *testing.T) {
	oldDir := skillDir
	oldType, oldBase := config.SkillHubType, config.SkillHubBase
	oldRepo, oldBranch := config.SkillHubRepo, config.SkillHubBranch
	defer func() {
		skillDir = oldDir
		config.SkillHubType, config.SkillHubBase = oldType, oldBase
		config.SkillHubRepo, config.SkillHubBranch = oldRepo, oldBranch
	}()

	skillDir = t.TempDir()
	config.SkillHubType, config.SkillHubBase = "gitea", ""
	config.SkillHubRepo, config.SkillHubBranch = "t/r", "main"

	content := []byte("# skill: demo\n# description: demo\n\ndef run(a):\n    return '{}'\n")
	sha := blobSHA(content)
	remoteSHA := sha
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"name": "skill.py", "type": "file", "sha": remoteSHA},
		})
	}))
	defer srv.Close()
	config.SkillHubBase = srv.URL

	dest := filepath.Join(skillDir, "demo")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "skill.py"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	writeHubMeta(dest, "demo", map[string]any{"version": "1.0.0"},
		map[string]string{"skill.py": sha})

	index := []map[string]any{{"name": "demo", "version": "1.0.0", "path": "demo"}}
	plan, err := CheckUpdate("demo", index)
	if err != nil {
		t.Fatal(err)
	}
	if needs, _ := plan["needs_update"].(bool); needs {
		t.Fatalf("内容未变却判为需要更新：%v", plan)
	}

	// 本地改动 → 更新（提示将覆盖）
	if err := os.WriteFile(filepath.Join(dest, "skill.py"), []byte("local patch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err = CheckUpdate("demo", index)
	if err != nil {
		t.Fatal(err)
	}
	if needs, _ := plan["needs_update"].(bool); !needs {
		t.Fatalf("本地改动未触发更新：%v", plan)
	}
	if modified, _ := plan["local_modified"].([]string); len(modified) != 1 || modified[0] != "skill.py" {
		t.Fatalf("local_modified=%v", plan["local_modified"])
	}

	// 恢复本地文件，远端内容变化（版本不变）→ 仍需更新
	if err := os.WriteFile(filepath.Join(dest, "skill.py"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	remoteSHA = blobSHA([]byte("new remote\n"))
	plan, err = CheckUpdate("demo", index)
	if err != nil {
		t.Fatal(err)
	}
	if needs, _ := plan["needs_update"].(bool); !needs {
		t.Fatalf("远端内容变化未触发更新：%v", plan)
	}
}
