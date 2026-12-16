package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go-shell/internal/chat"
	"go-shell/internal/config"
	"go-shell/internal/db"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "go-shell-server-work-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "创建临时目录失败: %v\n", err)
		os.Exit(1)
	}
	config.SQLitePath = filepath.Join(dir, "work_test.db")
	config.DBOnline = false
	config.AccessKey = ""
	if config.SummaryPageChars <= 0 {
		config.SummaryPageChars = 4000
	}
	if err := chat.EnsureDB(nil); err != nil {
		fmt.Fprintf(os.Stderr, "初始化 DB 失败: %v\n", err)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func newTestSession(t *testing.T) string {
	t.Helper()
	sid := fmt.Sprintf("srv-test-%d", time.Now().UnixNano())
	db.CreateSession(sid)
	return sid
}

func doRequest(t *testing.T, method, target string, body any, token string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	newMux().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func resultMap(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	res, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result map in %#v", out)
	}
	return res
}

func TestWorkSessionAndThreadNotFound(t *testing.T) {
	rec, out := doRequest(t, http.MethodGet, "/sessions/no-such-session/todo", nil, "")
	if rec.Code != 404 || out["code"] != "session_not_found" {
		t.Fatalf("status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/no-such-session/summary", nil, "")
	if rec.Code != 404 || out["code"] != "session_not_found" {
		t.Fatalf("status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/threads/no-such-thread/todo", nil, "")
	if rec.Code != 404 || out["code"] != "thread_not_found" {
		t.Fatalf("status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/threads/no-such-thread/summary", nil, "")
	if rec.Code != 404 || out["code"] != "thread_not_found" {
		t.Fatalf("status=%d body=%#v", rec.Code, out)
	}
}

func TestWorkTodoLifecycle(t *testing.T) {
	sid := newTestSession(t)

	rec, out := doRequest(t, http.MethodGet, "/sessions/"+sid+"/todo", nil, "")
	if rec.Code != 200 || out["status"] != "ok" {
		t.Fatalf("list status=%d body=%#v", rec.Code, out)
	}
	res := resultMap(t, out)
	if res["kind"] != "todo" || res["version"].(float64) != 0 {
		t.Fatalf("unexpected list result: %#v", res)
	}

	rec, out = doRequest(t, http.MethodPost, "/sessions/"+sid+"/todos", map[string]any{"content": "买牛奶"}, "")
	if rec.Code != 200 {
		t.Fatalf("add status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["version"].(float64) != 1 {
		t.Fatalf("version=%v want 1", res["version"])
	}
	changes, _ := res["changes"].([]any)
	if len(changes) != 1 {
		t.Fatalf("changes=%#v", res["changes"])
	}
	ch := changes[0].(map[string]any)
	if ch["number"].(float64) != 1 || ch["content"] != "买牛奶" || ch["status"] != "pending" {
		t.Fatalf("unexpected change: %#v", ch)
	}

	rec, out = doRequest(t, http.MethodPost, "/sessions/"+sid+"/todo", map[string]any{"items": []any{}}, "")
	if rec.Code != 400 || out["code"] != "bad_request" || out["error"] != "需要 content 或非空 items" {
		t.Fatalf("empty add status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPatch, "/sessions/"+sid+"/todo/1",
		map[string]any{"status": "done", "base_version": 1}, "")
	if rec.Code != 200 {
		t.Fatalf("update status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["version"].(float64) != 2 {
		t.Fatalf("version=%v want 2", res["version"])
	}
	changes, _ = res["changes"].([]any)
	ch = changes[0].(map[string]any)
	if ch["status"] != "done" {
		t.Fatalf("status=%v want done", ch["status"])
	}

	rec, out = doRequest(t, http.MethodPatch, "/sessions/"+sid+"/todo/1",
		map[string]any{"status": "pending", "base_version": 1}, "")
	if rec.Code != 409 || out["code"] != "version_conflict" {
		t.Fatalf("conflict status=%d body=%#v", rec.Code, out)
	}
	if out["current_version"].(float64) != 2 {
		t.Fatalf("current_version=%v want 2", out["current_version"])
	}

	rec, out = doRequest(t, http.MethodPatch, "/sessions/"+sid+"/todo/999",
		map[string]any{"status": "done"}, "")
	if rec.Code != 404 || out["code"] != "not_found" {
		t.Fatalf("not found update status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodDelete, "/sessions/"+sid+"/todo/1",
		map[string]any{"base_version": 2}, "")
	if rec.Code != 200 {
		t.Fatalf("delete status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	deleted, _ := res["deleted"].(map[string]any)
	if res["version"].(float64) != 3 || deleted["number"].(float64) != 1 {
		t.Fatalf("unexpected delete result: %#v", res)
	}

	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/todo", nil, "")
	if rec.Code != 200 {
		t.Fatalf("list after delete status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	items, _ := res["items"].([]any)
	if len(items) != 0 {
		t.Fatalf("items after delete=%#v", items)
	}

	tid := db.GetThreadIDForSession(sid, false)
	if tid == "" {
		t.Fatalf("thread id empty")
	}
	rec, out = doRequest(t, http.MethodPost, "/threads/"+tid+"/todo", map[string]any{"items": []any{
		map[string]any{"content": "thread item A"},
		map[string]any{"content": "thread item B"},
	}}, "")
	if rec.Code != 200 {
		t.Fatalf("thread add status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["version"].(float64) != 4 {
		t.Fatalf("thread add version=%v want 4", res["version"])
	}
	rec, out = doRequest(t, http.MethodGet, "/threads/"+tid+"/todos", nil, "")
	if rec.Code != 200 {
		t.Fatalf("thread list status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	items, _ = res["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("thread items=%#v", items)
	}
}

func TestWorkSummaryLifecycle(t *testing.T) {
	sid := newTestSession(t)

	rec, out := doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary", nil, "")
	if rec.Code != 200 {
		t.Fatalf("empty get status=%d body=%#v", rec.Code, out)
	}
	res := resultMap(t, out)
	if res["version"].(float64) != 0 || res["length"].(float64) != 0 || res["content"] != "" {
		t.Fatalf("unexpected empty summary: %#v", res)
	}
	if res["next_offset"] != nil || res["created_at"] != nil {
		t.Fatalf("unexpected null fields: %#v", res)
	}

	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary/1", nil, "")
	if rec.Code != 404 || out["code"] != "not_found" || out["version"].(float64) != 1 {
		t.Fatalf("missing version status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary", map[string]any{}, "")
	if rec.Code != 400 || out["code"] != "missing_base_version" ||
		out["error"] != "需要 base_version（期望的当前摘要版本）" {
		t.Fatalf("missing base status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary",
		map[string]any{"content": "你好世界abc", "base_version": 0}, "")
	if rec.Code != 200 {
		t.Fatalf("put status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["version"].(float64) != 1 || res["base_version"].(float64) != 0 ||
		res["source"] != "user_edit" || res["length"].(float64) != 7 {
		t.Fatalf("unexpected put result: %#v", res)
	}
	if res["note"] != "新摘要版本已保存（未触发压缩）；后续会话或下一次压缩使用最新版本。" {
		t.Fatalf("note=%v", res["note"])
	}

	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary", nil, "")
	if rec.Code != 200 {
		t.Fatalf("get status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["version"].(float64) != 1 || res["latest_version"].(float64) != 1 ||
		res["content"] != "你好世界abc" || res["total_chars"].(float64) != 7 ||
		res["length"].(float64) != 7 || res["next_offset"] != nil {
		t.Fatalf("unexpected summary: %#v", res)
	}

	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary?offset=1&max_chars=3", nil, "")
	if rec.Code != 200 {
		t.Fatalf("paged get status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["content"] != "好世界" || res["offset"].(float64) != 1 ||
		res["next_offset"].(float64) != 4 || res["total_chars"].(float64) != 7 {
		t.Fatalf("unexpected page: %#v", res)
	}

	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary?version=%231", nil, "")
	if rec.Code != 200 || resultMap(t, out)["version"].(float64) != 1 {
		t.Fatalf("hash version status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary/99", nil, "")
	if rec.Code != 404 || out["code"] != "not_found" || out["latest_version"].(float64) != 1 {
		t.Fatalf("missing version status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPatch, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 1, "old_text": "世界", "new_text": "Go"}, "")
	if rec.Code != 200 {
		t.Fatalf("old/new put status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["version"].(float64) != 2 || res["length"].(float64) != 7 {
		t.Fatalf("unexpected old/new result: %#v", res)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary/2", nil, "")
	if rec.Code != 200 || resultMap(t, out)["content"] != "你好Goabc" {
		t.Fatalf("version 2 get status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 2, "old_text": "zzz", "new_text": "x"}, "")
	if rec.Code != 400 || out["code"] != "old_text_not_found" {
		t.Fatalf("old_text missing status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 2, "content": "a a"}, "")
	if rec.Code != 200 {
		t.Fatalf("put repeated status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 3, "old_text": "a", "new_text": "b"}, "")
	if rec.Code != 400 || out["code"] != "old_text_not_unique" {
		t.Fatalf("old_text unique status=%d body=%#v", rec.Code, out)
	}
	if out["matches"].(float64) != 2 {
		t.Fatalf("matches=%v want 2", out["matches"])
	}

	rec, out = doRequest(t, http.MethodPost, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 3, "content": "latest"}, "")
	if rec.Code != 200 {
		t.Fatalf("put latest status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 3, "content": "stale"}, "")
	if rec.Code != 409 || out["code"] != "version_conflict" ||
		out["current_version"].(float64) != 4 {
		t.Fatalf("summary conflict status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 4, "new_text": "more"}, "")
	if rec.Code != 200 {
		t.Fatalf("append status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary", nil, "")
	if rec.Code != 200 || resultMap(t, out)["content"] != "latest\nmore" {
		t.Fatalf("append get status=%d body=%#v", rec.Code, out)
	}

	rec, out = doRequest(t, http.MethodPut, "/sessions/"+sid+"/summary",
		map[string]any{"base_version": 5, "content": "direct", "old_text": "x", "new_text": "y"}, "")
	if rec.Code != 200 {
		t.Fatalf("content priority status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary", nil, "")
	if rec.Code != 200 || resultMap(t, out)["content"] != "direct" {
		t.Fatalf("content priority get status=%d body=%#v", rec.Code, out)
	}

	tid := db.GetThreadIDForSession(sid, false)
	rec, out = doRequest(t, http.MethodGet, "/threads/"+tid+"/summaries", nil, "")
	if rec.Code != 200 || resultMap(t, out)["version"].(float64) != 6 {
		t.Fatalf("thread summary get status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodPost, "/threads/"+tid+"/summary",
		map[string]any{"base_version": 6, "content": "via thread"}, "")
	if rec.Code != 200 {
		t.Fatalf("thread summary put status=%d body=%#v", rec.Code, out)
	}
	res = resultMap(t, out)
	if res["version"].(float64) != 7 || res["thread_id"] != tid {
		t.Fatalf("unexpected thread put result: %#v", res)
	}
}

func TestWorkAuthRequired(t *testing.T) {
	oldKey := config.AccessKey
	config.AccessKey = "secret123"
	t.Cleanup(func() { config.AccessKey = oldKey })

	sid := newTestSession(t)
	rec, out := doRequest(t, http.MethodGet, "/sessions/"+sid+"/todo", nil, "")
	if rec.Code != 401 || out["code"] != "access_code_required" {
		t.Fatalf("missing auth status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/todo", nil, "wrong")
	if rec.Code != 401 || out["code"] != "access_code_invalid" {
		t.Fatalf("wrong auth status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/todo", nil, "secret123")
	if rec.Code != 200 || out["status"] != "ok" {
		t.Fatalf("valid auth status=%d body=%#v", rec.Code, out)
	}
	rec, out = doRequest(t, http.MethodGet, "/sessions/"+sid+"/summary", nil, "")
	if rec.Code != 401 {
		t.Fatalf("summary missing auth status=%d body=%#v", rec.Code, out)
	}
}
