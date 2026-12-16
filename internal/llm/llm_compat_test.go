package llm

import (
	"strings"
	"testing"

	"go-shell/internal/config"
	"go-shell/internal/db"
	"go-shell/internal/events"
)

type recordingSink struct {
	evts []map[string]any
}

func (r *recordingSink) Emit(evt map[string]any) {
	r.evts = append(r.evts, evt)
}

func TestSessionToken(t *testing.T) {
	if got := sessionToken(""); got != "" {
		t.Fatalf("空会话应返回空令牌，实际 %q", got)
	}
	id := "20261216_101010"
	got := sessionToken(id)
	want := "2380035e892d2406bae7c0551e0ecf41"
	if got != want {
		t.Fatalf("令牌不符：got=%q want=%q", got, want)
	}
	if got == id {
		t.Fatal("令牌不应等于原始会话 id")
	}
	if len(got) != 32 {
		t.Fatalf("令牌应为 32 位 hex，实际 %d", len(got))
	}
	if sessionToken(id) != got {
		t.Fatal("同一会话令牌应稳定")
	}
	if sessionToken("20261216_101011") == got {
		t.Fatal("不同会话令牌应不同")
	}
}

func TestHeadersUseSessionToken(t *testing.T) {
	oldKey, oldHeader := config.APIKey, config.SessionHeader
	oldExtra := config.ExtraHeaders
	t.Cleanup(func() {
		config.APIKey, config.SessionHeader, config.ExtraHeaders = oldKey, oldHeader, oldExtra
	})
	config.APIKey = "sk-test"
	config.SessionHeader = "x-opencode-session"
	config.ExtraHeaders = map[string]string{
		"x-trace":     "team-{session}",
		"x-del-empty": "",
	}
	h, err := headers("20261216_101010")
	if err != nil {
		t.Fatal(err)
	}
	want := sessionToken("20261216_101010")
	if h["X-Opencode-Session"] != want {
		t.Fatalf("会话头应为哈希令牌：%q", h["X-Opencode-Session"])
	}
	if h["X-Trace"] != "team-"+want {
		t.Fatalf("额外头 {{session}} 应替换为令牌：%q", h["X-Trace"])
	}
}

func TestToResponsesInputMessageType(t *testing.T) {
	messages := []map[string]any{
		{"role": "system", "content": "sys"},
		{"role": db.InsertUserRole, "content": "injected"},
		{"role": "user", "content": "hi"},
		{"role": "assistant", "content": "hello"},
		{"role": "assistant", "content": "", "tool_calls": []map[string]any{{
			"id": "call_1", "type": "function",
			"function": map[string]any{"name": "execute_system_command", "arguments": "{}"},
		}}},
		{"role": "tool", "tool_call_id": "call_1", "content": "ok"},
	}
	items := toResponsesInput(messages)
	if len(items) != 6 {
		t.Fatalf("input items=%d，期望 6：%#v", len(items), items)
	}
	for i := 0; i < 4; i++ {
		if items[i]["type"] != "message" {
			t.Fatalf("items[%d] 缺少 type=message：%#v", i, items[i])
		}
	}
	if items[1]["role"] != "user" {
		t.Fatalf("insert_user 应映射为 user：%#v", items[1])
	}
	if items[4]["type"] != "function_call" {
		t.Fatalf("function_call 类型被改坏：%#v", items[4])
	}
	if items[5]["type"] != "function_call_output" {
		t.Fatalf("function_call_output 类型被改坏：%#v", items[5])
	}
}

func TestReasoningItemExtractionAndEncryptedCheck(t *testing.T) {
	item := map[string]any{
		"type": "reasoning",
		"content": []any{
			"第一段",
			map[string]any{"type": "reasoning_text", "text": "第二段"},
		},
		"summary": []any{
			map[string]any{"text": "摘要段"},
		},
	}
	got := reasoningItemText(item)
	want := "第一段\n第二段\n摘要段"
	if got != want {
		t.Fatalf("reasoning item 文本=%q，期望 %q", got, want)
	}

	plain := map[string]any{
		"type":              "reasoning",
		"encrypted_content": "This is plain text reasoning, with punctuation.",
	}
	if got := reasoningItemText(plain); got != plain["encrypted_content"] {
		t.Fatalf("明文 encrypted_content 应提取，实际 %q", got)
	}
	// 标准 base64 密文含 = / + 等字符，应保守跳过
	cipher := map[string]any{
		"type":              "reasoning",
		"encrypted_content": "U2FsdGVkX1+abc/def==",
	}
	if got := reasoningItemText(cipher); got != "" {
		t.Fatalf("base64 密文不应展示，实际 %q", got)
	}
	urlsafe := map[string]any{
		"type":              "reasoning",
		"encrypted_content": "abc_def-ghi==",
	}
	if got := reasoningItemText(urlsafe); got != "" {
		t.Fatalf("urlsafe base64 不应展示，实际 %q", got)
	}
	if encryptedTextLooksLikeReasoning("AAAAAAAAAAAAAAAA") {
		t.Fatal("纯字母数字无文本信号不应判为明文思考")
	}
}

func TestFeedReasoningMergedDedup(t *testing.T) {
	sink := &recordingSink{}
	result := &StreamResult{}
	feedReasoningMerged(result, sink, "hello world")
	if result.Reasoning != "hello world" || len(sink.evts) != 1 {
		t.Fatalf("首次合并失败：%q evts=%d", result.Reasoning, len(sink.evts))
	}
	// 完全包含：跳过
	feedReasoningMerged(result, sink, "hello world")
	if result.Reasoning != "hello world" || len(sink.evts) != 1 {
		t.Fatalf("重复文本不应再次发送：%q evts=%d", result.Reasoning, len(sink.evts))
	}
	feedReasoningMerged(result, sink, "world")
	if result.Reasoning != "hello world" || len(sink.evts) != 1 {
		t.Fatalf("被包含子串不应再次发送：%q evts=%d", result.Reasoning, len(sink.evts))
	}
	// 已流过的前缀只补尾巴
	feedReasoningMerged(result, sink, "hello world!")
	if result.Reasoning != "hello world!" || len(sink.evts) != 2 {
		t.Fatalf("前缀合并应只补尾巴：%q evts=%d", result.Reasoning, len(sink.evts))
	}
	last := sink.evts[len(sink.evts)-1]
	if last["t"] != "reasoning" || last["content"] != "!" {
		t.Fatalf("尾部事件不符：%#v", last)
	}
	// 完全不同：追加
	feedReasoningMerged(result, sink, "next")
	if result.Reasoning != "hello world!next" || len(sink.evts) != 3 {
		t.Fatalf("不同文本应追加：%q evts=%d", result.Reasoning, len(sink.evts))
	}
}

func TestReasoningItemFeedDedup(t *testing.T) {
	sink := &recordingSink{}
	result := &StreamResult{}
	item := map[string]any{"type": "reasoning", "content": []any{"think"}}
	feedReasoningItem(result, sink, item)
	feedReasoningItem(result, sink, item)
	if result.Reasoning != "think" || len(sink.evts) != 1 {
		t.Fatalf("output_item.done 与 completed 重复提取应去重：%q evts=%d", result.Reasoning, len(sink.evts))
	}
	if !strings.Contains(result.Reasoning, "think") {
		t.Fatal("reasoning 文本丢失")
	}
	var _ events.Sink = sink
}

func TestToResponsesInputHandlesOutputItemsAndToolCallsAny(t *testing.T) {
	messages := []map[string]any{
		{
			"role": "assistant", "content": "",
			"output_items": []any{
				map[string]any{"type": "message", "role": "assistant", "content": "hi"},
			},
		},
		{
			"role": "assistant", "content": "call",
			"tool_calls": []any{
				map[string]any{
					"id": "c1", "type": "function",
					"function": map[string]any{"name": "f", "arguments": "{}"},
				},
			},
		},
	}
	items := toResponsesInput(messages)
	if len(items) != 3 {
		t.Fatalf("items=%d，期望 3：%#v", len(items), items)
	}
	if items[0]["type"] != "message" || items[0]["role"] != "assistant" {
		t.Fatalf("output_items 应原样透传：%#v", items[0])
	}
	if items[1]["type"] != "message" || items[2]["type"] != "function_call" {
		t.Fatalf("tool_calls fallback 不符：%#v", items)
	}
	if items[2]["name"] != "f" || items[2]["call_id"] != "c1" {
		t.Fatalf("function_call 字段不符：%#v", items[2])
	}
}

func TestNormalizeChatUsageNullCacheFields(t *testing.T) {
	u := normalizeChatUsage(map[string]any{
		"prompt_tokens":            float64(100),
		"completion_tokens":        float64(20),
		"prompt_cache_hit_tokens":  nil,
		"prompt_cache_miss_tokens": nil,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": float64(30),
		},
	})
	if u == nil || u.PromptCacheHitTokens != 30 || u.PromptCacheMissTokens != 70 {
		t.Fatalf("null 缓存字段应回退 prompt_tokens_details：%+v", u)
	}
}
