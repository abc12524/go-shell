// Package llm：API 调用层：流式请求 + 工具调用循环（对应 core/llm.py）
//
// - responses：DeepSeek 官方 Responses API（默认；支持服务端内置 web_search）
// - chat：OpenAI 兼容 Chat Completions API（OpenCode Zen / OpenCode Go 等网关）
package llm

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go-shell/internal/config"
	"go-shell/internal/db"
	"go-shell/internal/events"
	"go-shell/internal/interject"
	"go-shell/internal/notify"
	"go-shell/internal/recall"
	"go-shell/internal/tlsconfig"
	"go-shell/internal/toolcall"
	"go-shell/internal/tools"
)

// Usage 归一化后的 token 用量
type Usage struct {
	PromptTokens          int64
	CompletionTokens      int64
	PromptCacheHitTokens  int64
	PromptCacheMissTokens int64
	TotalTokens           int64
	ReasoningTokens       int64

	// 最近一次请求的上下文窗口水位（不是累计值），用于末尾展示。
	ContextUsedTokens   int64
	ContextWindowTokens int64
	ContextPercent      float64
}

// StreamResult 单次流式请求结果（两协议签名一致）
type StreamResult struct {
	Content     string
	Reasoning   string
	ToolCalls   []map[string]any
	OutputItems []map[string]any
	Usage       *Usage
}

var transientStatus = map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true}

// ---------- 消息格式转换 ----------

// toResponsesInput 聊天格式 → Responses API input items
func toResponsesInput(messages []map[string]any) []map[string]any {
	var items []map[string]any
	for _, m := range messages {
		role, _ := m["role"].(string)
		if role == db.InsertUserRole {
			role = "user"
		}
		switch role {
		case "system", "user":
			items = append(items, map[string]any{"type": "message", "role": role, "content": stringOf(m["content"])})
		case "assistant":
			if outputItems := mapList(m["output_items"]); len(outputItems) > 0 {
				for _, oi := range outputItems {
					items = append(items, oi)
				}
			} else {
				if content := stringOf(m["content"]); content != "" {
					items = append(items, map[string]any{"type": "message", "role": "assistant", "content": content})
				}
				if reasoning := stringOf(m["reasoning_content"]); reasoning != "" {
					items = append(items, map[string]any{
						"type":    "reasoning",
						"content": []map[string]any{{"type": "reasoning_text", "text": reasoning}},
					})
				}
				for _, tc := range toolCallList(m["tool_calls"]) {
					items = append(items, map[string]any{
						"type": "function_call", "call_id": toolcall.ID(tc),
						"name": toolcall.Name(tc), "arguments": toolcall.Arguments(tc),
					})
				}
			}
		case "tool":
			items = append(items, map[string]any{
				"type": "function_call_output", "call_id": m["tool_call_id"],
				"output": stringOf(m["content"]),
			})
		}
	}
	return items
}

// toResponsesTools 聊天格式 tool schema → Responses API 格式
func toResponsesTools(tools []map[string]any) []map[string]any {
	var out []map[string]any
	for _, t := range tools {
		ttype, _ := t["type"].(string)
		if ttype == "function" {
			fn, _ := t["function"].(map[string]any)
			item := map[string]any{"type": "function", "name": fn["name"]}
			if d, ok := fn["description"]; ok && d != nil {
				item["description"] = d
			}
			if p, ok := fn["parameters"]; ok && p != nil {
				item["parameters"] = p
			}
			out = append(out, item)
		} else if ttype == "web_search" {
			out = append(out, map[string]any{"type": "web_search"})
		}
	}
	return out
}

// toChatMessages 聊天格式 → Chat Completions 请求消息
func toChatMessages(messages []map[string]any) []map[string]any {
	var out []map[string]any
	for _, m := range messages {
		role, _ := m["role"].(string)
		if role == db.InsertUserRole {
			role = "user"
		}
		switch role {
		case "system", "user":
			out = append(out, map[string]any{"role": role, "content": stringOf(m["content"])})
		case "assistant":
			msg := map[string]any{"role": "assistant", "content": stringOf(m["content"])}
			if reasoning := stringOf(m["reasoning_content"]); reasoning != "" {
				msg["reasoning_content"] = reasoning
			}
			if tcs := toolCallList(m["tool_calls"]); len(tcs) > 0 {
				var serialized []map[string]any
				for _, tc := range tcs {
					serialized = append(serialized, map[string]any{
						"id": toolcall.ID(tc), "type": "function",
						"function": map[string]any{"name": toolcall.Name(tc), "arguments": toolcall.Arguments(tc)},
					})
				}
				msg["tool_calls"] = serialized
			}
			out = append(out, msg)
		case "tool":
			out = append(out, map[string]any{
				"role": "tool", "tool_call_id": m["tool_call_id"], "content": stringOf(m["content"]),
			})
		}
	}
	return out
}

// toChatTools 仅保留 function 工具
func toChatTools(tools []map[string]any) []map[string]any {
	var out []map[string]any
	for _, t := range tools {
		if t["type"] == "function" {
			out = append(out, t)
		}
	}
	return out
}

func mapList(v any) []map[string]any {
	switch list := v.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, raw := range list {
			if m, ok := raw.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func toolCallList(v any) []map[string]any {
	return mapList(v)
}

func stringOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// ---------- HTTP ----------

func apiURL(path string) string {
	base := strings.TrimRight(config.BaseURL, "/")
	if strings.HasSuffix(base, "/"+path) {
		return base
	}
	return base + "/" + path
}

// sessionToken 会话 id 的对外令牌：发送哈希令牌，不暴露日期时间原值。
// 同一会话稳定、不同会话不可预测；32 位小写十六进制满足网关格式要求。
func sessionToken(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("shell-tool:" + sessionID))
	return hex.EncodeToString(sum[:])[:32]
}

func headers(sessionID string) (map[string]string, error) {
	if config.APIKey == "" {
		return nil, fmt.Errorf("DEEPSEEK_API_KEY 未设置")
	}
	h := map[string]string{
		"Authorization": "Bearer " + config.APIKey,
		"Content-Type":  "application/json",
	}
	if config.UserAgent != "" {
		h["User-Agent"] = config.UserAgent
	}
	token := sessionToken(sessionID)
	if config.SessionHeader != "" && token != "" {
		h[http.CanonicalHeaderKey(config.SessionHeader)] = token
	}
	// 额外请求头：任意 k=v，值里的 {session} 换会话 id 的哈希令牌；空值表示删除该头。
	for name, value := range config.ExtraHeaders {
		key := http.CanonicalHeaderKey(strings.TrimSpace(name))
		if key == "" {
			continue
		}
		if value == "" {
			delete(h, key)
			continue
		}
		h[key] = strings.ReplaceAll(value, "{session}", token)
	}
	return h, nil
}

var errMessageRe = regexp.MustCompile(`"message"\s*:\s*"([^"]+)"`)

// APIError 服务端返回非 200 的错误（带状态码）。
// 上层据此区分「服务繁忙，稍后重试」与「配置 / 网络问题」，不必再猜错误文案。
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return fmt.Sprintf("API %d: %s", e.Status, e.Msg) }

// dialHint 针对常见的连接层失败补一句可操作的提示；认不出来就返回空串，不瞎猜。
func dialHint(err error) string {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "server misbehaving"),
		strings.Contains(msg, "lookup ") && strings.Contains(msg, ":53"):
		return "\n疑似 DNS 解析失败：检查本机 DNS 设置；Android/Termux 上纯 Go 二进制还需可读的 /etc/resolv.conf" +
			"（可 proot -b $PREFIX/etc/resolv.conf:/etc/resolv.conf 运行）"
	case strings.Contains(msg, "x509"), strings.Contains(msg, "certificate"):
		return "\n疑似根证书缺失：Android/Termux 上设置 SSL_CERT_FILE=$PREFIX/etc/tls/cert.pem"
	case strings.Contains(msg, "network is unreachable"), strings.Contains(msg, "no route to host"),
		strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "handshake timeout"),
		strings.Contains(msg, "connection refused"):
		return "\n检查网络连通性与代理设置（HTTP_PROXY / HTTPS_PROXY）"
	}
	return ""
}

// streamClient 流式请求客户端：保留默认代理 / 连接池，再套上出站 TLS 配置。
func streamClient() (*http.Client, error) {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		tr = &http.Transport{}
	} else {
		tr = tr.Clone()
	}
	if err := tlsconfig.Apply(tr); err != nil {
		return nil, err
	}
	return &http.Client{Transport: tr, Timeout: 0}, nil // 流式：不设总超时，依赖 ctx
}

// postStream 发起流式 POST（带瞬时错误重试与 stream_options 容错）
func postStream(ctx context.Context, path string, hdrs map[string]string, payload map[string]any, sink events.Sink) (io.ReadCloser, error) {
	url := apiURL(path)
	client, err := streamClient()
	if err != nil {
		return nil, fmt.Errorf("TLS 配置错误：%v", err)
	}
	attempts := config.MaxAPIAttempts
	for attempt := 1; attempt <= attempts; attempt++ {
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(string(body)))
		if err != nil {
			return nil, fmt.Errorf("API 请求异常: %v", err)
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("API 连接失败：%v%s", err, dialHint(err))
		}
		if resp.StatusCode == 200 {
			return resp.Body, nil
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		bodyText := string(raw)
		status := resp.StatusCode
		if strings.Contains(strings.ToLower(bodyText), "stream_options") && payload["stream_options"] != nil {
			delete(payload, "stream_options")
			continue
		}
		if transientStatus[status] && attempt < attempts {
			delay := time.Duration(1<<uint(attempt)) * time.Second
			events.Warning(sink, fmt.Sprintf("API %d（服务繁忙/限流），%ds 后自动重试（第 %d/%d 次）",
				status, int(delay.Seconds()), attempt, attempts-1), "api_retry")
			select {
			case <-time.After(delay):
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		msg := strings.TrimSpace(bodyText)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if m := errMessageRe.FindStringSubmatch(bodyText); m != nil {
			msg = m[1]
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", status)
		}
		return nil, &APIError{Status: status, Msg: msg}
	}
	return nil, fmt.Errorf("API 请求失败")
}

// iterSSE 逐条解析 SSE 的 data: 行
func iterSSE(reader io.ReadCloser) chan map[string]any {
	ch := make(chan map[string]any, 32)
	go func() {
		defer close(ch)
		defer reader.Close()
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 1024*1024), 8*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			dataStr := strings.TrimSpace(line[5:])
			if dataStr == "[DONE]" {
				return
			}
			var evt map[string]any
			if json.Unmarshal([]byte(dataStr), &evt) == nil {
				ch <- evt
			}
		}
	}()
	return ch
}

// ---------- usage 归一化 ----------

func normalizeUsage(usage map[string]any) *Usage {
	if usage == nil {
		return nil
	}
	in := intOf(usage["input_tokens"])
	out := intOf(usage["output_tokens"])
	var cached int64
	if d, ok := usage["input_tokens_details"].(map[string]any); ok {
		cached = intOf(d["cached_tokens"])
	}
	var reasoning int64
	if d, ok := usage["output_tokens_details"].(map[string]any); ok {
		reasoning = intOf(d["reasoning_tokens"])
	}
	return &Usage{
		PromptTokens: in, CompletionTokens: out,
		PromptCacheHitTokens: cached, PromptCacheMissTokens: in - cached,
		TotalTokens: in + out, ReasoningTokens: reasoning,
	}
}

func normalizeChatUsage(usage map[string]any) *Usage {
	if usage == nil {
		return nil
	}
	in := intOf(usage["prompt_tokens"])
	out := intOf(usage["completion_tokens"])
	var hit, miss int64
	hasHit := false
	hasMiss := false
	if v, ok := usage["prompt_cache_hit_tokens"]; ok && v != nil {
		hit = intOf(v)
		hasHit = true
	}
	if v, ok := usage["prompt_cache_miss_tokens"]; ok && v != nil {
		miss = intOf(v)
		hasMiss = true
	}
	if !hasHit {
		var cached int64
		if d, ok := usage["prompt_tokens_details"].(map[string]any); ok {
			cached = intOf(d["cached_tokens"])
		}
		hit = cached
		miss = in - cached
	} else if !hasMiss {
		miss = in - hit
	}
	var reasoning int64
	if d, ok := usage["completion_tokens_details"].(map[string]any); ok {
		reasoning = intOf(d["reasoning_tokens"])
	}
	total := intOf(usage["total_tokens"])
	if total == 0 {
		total = in + out
	}
	return &Usage{
		PromptTokens: in, CompletionTokens: out,
		PromptCacheHitTokens: hit, PromptCacheMissTokens: miss,
		TotalTokens: total, ReasoningTokens: reasoning,
	}
}

func intOf(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

// AddUsage 累加 usage
func AddUsage(total, u *Usage) *Usage {
	if u == nil {
		return total
	}
	if total == nil {
		total = &Usage{}
	}
	total.PromptTokens += u.PromptTokens
	total.CompletionTokens += u.CompletionTokens
	total.PromptCacheHitTokens += u.PromptCacheHitTokens
	total.PromptCacheMissTokens += u.PromptCacheMissTokens
	total.TotalTokens += u.TotalTokens
	total.ReasoningTokens += u.ReasoningTokens
	return total
}

// ---------- 流式实现 ----------

func feedReasoning(result *StreamResult, sink events.Sink, text string) {
	if text == "" {
		return
	}
	result.Reasoning += text
	events.Emit(sink, map[string]any{"t": "reasoning", "content": text})
}

// feedReasoningMerged 合并一段完整思考：已经流过的前缀只补尾巴，完全包含的文本直接跳过。
func feedReasoningMerged(result *StreamResult, sink events.Sink, text string) {
	if text == "" {
		return
	}
	if result.Reasoning == "" {
		feedReasoning(result, sink, text)
		return
	}
	if strings.Contains(result.Reasoning, text) {
		return
	}
	have := len(result.Reasoning)
	if len(text) >= have && text[:have] == result.Reasoning {
		if len(text) > have {
			feedReasoning(result, sink, text[have:])
		}
		return
	}
	feedReasoning(result, sink, text)
}

func reasoningArrayJoin(sb *strings.Builder, arr any) {
	list, ok := arr.([]any)
	if !ok {
		return
	}
	for _, raw := range list {
		var t string
		switch v := raw.(type) {
		case string:
			t = v
		case map[string]any:
			t = stringOf(v["text"])
		}
		if t == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(t)
	}
}

// encryptedTextLooksLikeReasoning 保守判定 encrypted_content 是否为明文思考：
// 标准密文是 base64（含 + / = _ -），只允许字母数字/空白/常见标点，且同时有字母数字与文本信号。
func encryptedTextLooksLikeReasoning(s string) bool {
	if s == "" || !utf8.ValidString(s) || len(s) > 262144 {
		return false
	}
	hasWord := false
	hasTextSignal := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			hasTextSignal = true
			continue
		}
		if c < 0x20 || c == 0x7f {
			return false
		}
		if c >= 0x80 {
			hasWord = true
			hasTextSignal = true
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			hasWord = true
			continue
		}
		if strings.IndexByte(".,;:!?'\"()[]{}<>", c) >= 0 {
			hasWord = true
			hasTextSignal = true
			continue
		}
		return false
	}
	return hasWord && hasTextSignal
}

func reasoningItemText(item map[string]any) string {
	if item == nil {
		return ""
	}
	if t, _ := item["type"].(string); t != "reasoning" {
		return ""
	}
	var sb strings.Builder
	if arr, ok := item["content"]; ok {
		reasoningArrayJoin(&sb, arr)
	}
	if arr, ok := item["summary"]; ok {
		reasoningArrayJoin(&sb, arr)
	}
	if sb.Len() == 0 {
		if enc := stringOf(item["encrypted_content"]); encryptedTextLooksLikeReasoning(enc) {
			sb.WriteString(enc)
		}
	}
	return sb.String()
}

func feedReasoningItem(result *StreamResult, sink events.Sink, item map[string]any) {
	if t := reasoningItemText(item); t != "" {
		feedReasoningMerged(result, sink, t)
	}
}

// StreamResponsesAPI 调用 Responses API 流式接口
func StreamResponsesAPI(ctx context.Context, messages []map[string]any, sink events.Sink, sessionID string) (*StreamResult, error) {
	instructions, inputItems := splitInstructions(messages)

	if config.DebugSendSeq {
		debugSeq(inputItems, "role", "type")
	}

	payload := map[string]any{
		"model":       config.Model,
		"input":       inputItems,
		"tools":       toResponsesTools(tools.ToolsSchema()),
		"tool_choice": "auto",
		"stream":      true,
	}
	if instructions != "" {
		payload["instructions"] = instructions
	}
	hdrs, err := headers(sessionID)
	if err != nil {
		return nil, err
	}
	body, err := postStream(ctx, "responses", hdrs, payload, sink)
	if err != nil {
		return nil, err
	}

	result := &StreamResult{}
	fcByIdx := map[string]*map[string]any{}
	searchShown := false

	for ev := range iterSSE(body) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ctype, _ := ev["type"].(string)
		switch {
		case ctype == "response.output_item.added":
			item, _ := ev["item"].(map[string]any)
			itype, _ := item["type"].(string)
			if itype == "function_call" {
				idx := fmt.Sprint(ev["output_index"])
				fcByIdx[idx] = &map[string]any{
					"id": item["call_id"], "name": item["name"], "arguments": "",
				}
			} else if itype == "web_search_call" {
				id, _ := item["id"].(string)
				events.Search(sink, "call", id, !searchShown)
				searchShown = true
			}
		case strings.HasPrefix(ctype, "response.web_search_call."):
			events.Search(sink, ctype[len("response.web_search_call."):], "", false)
		case ctype == "response.function_call_arguments.delta":
			idx := fmt.Sprint(ev["output_index"])
			if fc, ok := fcByIdx[idx]; ok {
				m := *fc
				m["arguments"] = stringOf(m["arguments"]) + stringOf(ev["delta"])
			}
		case ctype == "response.reasoning_text.delta" || ctype == "response.reasoning_summary_text.delta":
			// reasoning_text：DeepSeek 官方 Responses API 的思维链正文；
			// reasoning_summary_text：LiteLLM 等网关把思维链放在 reasoning.summary（摘要文本）里，
			// 两者语义相同（模型的思考过程），统一累积并流式渲染。
			if delta := stringOf(ev["delta"]); delta != "" {
				feedReasoning(result, sink, delta)
			}
		case ctype == "response.reasoning_text.done" || ctype == "response.reasoning_summary_text.done":
			// 兜底：个别网关不逐字发送 delta，只在 done 里给完整文本；合并去重
			text := stringOf(ev["text"])
			if text == "" {
				text = stringOf(ev["delta"])
			}
			if text != "" {
				feedReasoningMerged(result, sink, text)
			}
		case ctype == "response.output_item.done":
			// 有的网关把思考放在 reasoning output item 里，没有 reasoning delta
			item, _ := ev["item"].(map[string]any)
			feedReasoningItem(result, sink, item)
		case ctype == "response.output_text.delta":
			if delta := stringOf(ev["delta"]); delta != "" {
				result.Content += delta
				events.Emit(sink, map[string]any{"t": "content", "content": delta})
			}
		case ctype == "response.completed":
			final, _ := ev["response"].(map[string]any)
			if u, ok := final["usage"].(map[string]any); ok {
				result.Usage = normalizeUsage(u)
			}
			result.OutputItems = extractOutputItems(final["output"])
			// 没有 output_item.done 时，completed 里的 reasoning item 是最后机会；已流过的去重
			if outputList, ok := final["output"].([]any); ok {
				for _, raw := range outputList {
					if item, ok := raw.(map[string]any); ok {
						feedReasoningItem(result, sink, item)
					}
				}
			}
		case ctype == "response.failed":
			resp, _ := ev["response"].(map[string]any)
			errObj, _ := resp["error"].(map[string]any)
			errMsg := ""
			if errObj != nil {
				if m, ok := errObj["message"].(string); ok {
					errMsg = m
				}
			}
			if errMsg == "" {
				errMsg = fmt.Sprint(errObj)
			}
			return nil, fmt.Errorf("Responses API 请求失败: %s", errMsg)
		}
	}

	// 按 output_index 排序收集 function_call
	result.ToolCalls = collectCalls(fcByIdx)
	return result, nil
}

// StreamChatCompletions 调用 OpenAI 兼容 Chat Completions 流式接口
func StreamChatCompletions(ctx context.Context, messages []map[string]any, sink events.Sink, sessionID string) (*StreamResult, error) {
	chatMessages := toChatMessages(messages)
	payload := map[string]any{
		"model":          config.Model,
		"messages":       chatMessages,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	chatTools := toChatTools(tools.ToolsSchema())
	if len(chatTools) > 0 {
		payload["tools"] = chatTools
		payload["tool_choice"] = "auto"
	}
	if config.DebugSendSeq {
		debugSeq(chatMessages, "role", "")
	}
	hdrs, err := headers(sessionID)
	if err != nil {
		return nil, err
	}
	body, err := postStream(ctx, "chat/completions", hdrs, payload, sink)
	if err != nil {
		return nil, err
	}

	result := &StreamResult{}
	toolAcc := map[int]*map[string]any{}

	for chunk := range iterSSE(body) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if u, ok := chunk["usage"].(map[string]any); ok {
			result.Usage = normalizeChatUsage(u)
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		// DeepSeek 返回 reasoning_content，部分网关（LiteLLM / vLLM / SGLang）返回 reasoning
		r := stringOf(delta["reasoning_content"])
		if r == "" {
			r = stringOf(delta["reasoning"])
		}
		if r != "" {
			result.Reasoning += r
			events.Emit(sink, map[string]any{"t": "reasoning", "content": r})
		}
		if c := stringOf(delta["content"]); c != "" {
			result.Content += c
			events.Emit(sink, map[string]any{"t": "content", "content": c})
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, tcv := range tcs {
				tc, _ := tcv.(map[string]any)
				if tc == nil {
					continue
				}
				idx := 0
				if v, ok := tc["index"].(float64); ok {
					idx = int(v)
				}
				slot := toolAcc[idx]
				if slot == nil {
					m := map[string]any{"id": "", "name": "", "arguments": ""}
					slot = &m
					toolAcc[idx] = slot
				}
				m := *slot
				if id := stringOf(tc["id"]); id != "" {
					m["id"] = id
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					if n := stringOf(fn["name"]); n != "" {
						m["name"] = n
					}
					if a := stringOf(fn["arguments"]); a != "" {
						m["arguments"] = stringOf(m["arguments"]) + a
					}
				}
			}
		}
	}

	// 按 index 排序收集
	idxs := make([]int, 0, len(toolAcc))
	for i := range toolAcc {
		idxs = append(idxs, i)
	}
	for i := 1; i < len(idxs); i++ {
		for j := i; j > 0 && idxs[j] < idxs[j-1]; j-- {
			idxs[j], idxs[j-1] = idxs[j-1], idxs[j]
		}
	}
	for _, i := range idxs {
		result.ToolCalls = append(result.ToolCalls, *toolAcc[i])
	}
	return result, nil
}

// StreamLLM 按 config.APIType 分发
func StreamLLM(ctx context.Context, messages []map[string]any, sink events.Sink, sessionID string) (*StreamResult, error) {
	if config.APIType == "chat" {
		return StreamChatCompletions(ctx, messages, sink, sessionID)
	}
	return StreamResponsesAPI(ctx, messages, sink, sessionID)
}

func splitInstructions(messages []map[string]any) (string, []map[string]any) {
	items := toResponsesInput(messages)
	instructions := ""
	if len(items) > 0 {
		if role, _ := items[0]["role"].(string); role == "system" {
			instructions, _ = items[0]["content"].(string)
			items = items[1:]
		}
	}
	return instructions, items
}

func extractOutputItems(output any) []map[string]any {
	list, ok := output.([]any)
	if !ok {
		return nil
	}
	var out []map[string]any
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		if t != "message" && t != "reasoning" && t != "web_search_call" && t != "function_call" {
			continue
		}
		cleaned := map[string]any{}
		for k, v := range m {
			if v != nil {
				cleaned[k] = v
			}
		}
		out = append(out, cleaned)
	}
	return out
}

func collectCalls(fcByIdx map[string]*map[string]any) []map[string]any {
	idxs := make([]int, 0, len(fcByIdx))
	for k := range fcByIdx {
		if i, err := strconv.Atoi(k); err == nil {
			idxs = append(idxs, i)
		}
	}
	for i := 1; i < len(idxs); i++ {
		for j := i; j > 0 && idxs[j] < idxs[j-1]; j-- {
			idxs[j], idxs[j-1] = idxs[j-1], idxs[j]
		}
	}
	var out []map[string]any
	for _, i := range idxs {
		fc := *fcByIdx[strconv.Itoa(i)]
		out = append(out, map[string]any{
			"id": fc["id"], "type": "function",
			"function": map[string]any{"name": fc["name"], "arguments": fc["arguments"]},
		})
	}
	return out
}

func debugSeq(items []map[string]any, roleKey, typeKey string) {
	var parts []string
	for _, m := range items {
		role := "?"
		if roleKey != "" {
			if r, ok := m[roleKey].(string); ok && r != "" {
				role = r
			}
		}
		if typeKey != "" {
			if t, ok := m[typeKey].(string); ok && t != "" && role == "?" {
				role = t
			}
		}
		blob, _ := json.Marshal(m)
		parts = append(parts, fmt.Sprintf("%s:%s", role, fmt.Sprintf("%x", md5Short(blob))))
	}
	fmt.Println("DBGSEQ> " + strings.Join(parts, " | "))
}

func md5Short(b []byte) uint32 {
	var h uint32 = 2166136261
	for _, c := range b {
		h ^= uint32(c)
		h *= 16777619
	}
	return h & 0xffffff
}

// ---------- 工具调用循环 ----------

var forceFinalWarning = "<system-reminder>\n<user_warning>\n本轮已达到工具调用次数上限，请不要再调用工具，直接基于已有信息给出最终回答。\n</user_warning>\n</system-reminder>"

// toolRoundsHintMsg 工具轮数较多时的软提醒：只建议先总结，不限制后续调用
func toolRoundsHintMsg(n int) string {
	return fmt.Sprintf(
		"<system-reminder>\n<user_hint>\n本轮已连续执行 %d 轮工具调用。若现有信息已足够回答，"+
			"可以先给出阶段性总结或最终回答；若还需要继续调用工具，照常继续即可，不设上限。\n"+
			"</user_hint>\n</system-reminder>", n)
}

// BuildAssistantMsg 构建可序列化的 assistant 消息
func BuildAssistantMsg(content, reasoning string, toolCalls []map[string]any, outputItems []map[string]any) map[string]any {
	msg := map[string]any{"role": "assistant", "content": content}
	if reasoning != "" {
		msg["reasoning_content"] = reasoning
	}
	if len(outputItems) > 0 {
		msg["output_items"] = outputItems
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	return msg
}

// persist 统一持久化出口：写本地库 + 同步 OV 会话
func persist(sessionID, ovSessionID string, msgs []map[string]any) {
	if sessionID != "" {
		db.AppendMessages(sessionID, msgs)
	}
	recall.OpenVikingCapture(ovSessionID, msgs)
}

// ---------- 上下文压缩（硬水位 / todo 注入） ----------

const compressMaxChars = 60000

type hardState struct {
	Reminded           bool
	LocalCompressCount int
}

func buildTodoAttachMessage(sessionID string) map[string]any {
	if sessionID == "" {
		return nil
	}
	block, _ := tools.TodoBlockForSession(sessionID)
	if block == "" {
		return nil
	}
	return map[string]any{"role": db.InsertUserRole, "content": block}
}

func latestTodoBlockContent(messages []map[string]any) (string, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if isTodoBlockMessage(messages[i]) {
			return contentText(messages[i]), true
		}
	}
	return "", false
}

func attachTodoBlock(messages []map[string]any, sessionID, ovSessionID string, msg map[string]any) ([]map[string]any, map[string]any) {
	if msg == nil {
		msg = buildTodoAttachMessage(sessionID)
	}
	if msg == nil {
		return messages, nil
	}
	newContent := stringOf(msg["content"])
	if cur, ok := latestTodoBlockContent(messages); ok && cur == newContent {
		return messages, nil
	}
	messages = append(messages, msg)
	persist(sessionID, ovSessionID, []map[string]any{msg})
	return messages, msg
}

func compressMessages(sink events.Sink, messages []map[string]any, summaryText, reason string,
	snap *ContextSnapshot, sessionID, ovSessionID string, newHistory *[]map[string]any,
	mode string, writeDoc bool) []map[string]any {
	summaryText = strings.TrimSpace(summaryText)
	if summaryText == "" {
		return messages
	}
	runes := []rune(summaryText)
	if len(runes) > compressMaxChars {
		summaryText = strings.TrimRightFunc(string(runes[:compressMaxChars]), unicode.IsSpace) +
			"\n…（超出上限，已截断）"
	}
	var uidVal any
	if writeDoc && sessionID != "" && mode == "local" {
		// 兼容旧调用：本地兜底摘要只作用于当前内存上下文，不生成摘要版本 / 写正式文档。
		if id, _, err := db.SaveHandoff(sessionID, summaryText); err == nil {
			uidVal = id
		} else {
			events.Warning(sink, "自动压缩摘要已生效，但持久化交接文档失败："+err.Error(), "context_compress_save_failed")
		}
	}
	beforeCount := len(messages)
	beforeTokens := estimateMessagesTokens(messages)
	beforeSnap := snap
	if beforeSnap == nil {
		s := snapshotForContext(messages, nil, nil)
		beforeSnap = &s
	}
	todoMsg := buildTodoAttachMessage(sessionID)
	var extra []map[string]any
	if todoMsg != nil {
		extra = []map[string]any{todoMsg}
	}
	newMessages := rebuildMessages(messages, summaryText, RebuildOptions{
		Reason:        reason,
		Limit:         beforeSnap.Limit,
		ExtraMessages: extra,
	})
	messages = newMessages
	if todoMsg != nil {
		messages, _ = attachTodoBlock(messages, sessionID, ovSessionID, todoMsg)
	}
	afterSnap := snapshotForContext(messages, nil, nil)
	afterTokens := estimateMessagesTokens(messages)
	if afterTokens >= beforeTokens {
		events.Warning(sink, fmt.Sprintf("压缩后上下文未变小（估算 %d → %d tokens），仍按当前摘要生效",
			beforeTokens, afterTokens), "context_compress_not_smaller")
	}
	_ = uidVal

	if reason == "manual" {
		msg := fmt.Sprintf("已按 compress_context 交接文档压缩当前上下文：%d → %d 条消息，估算 %d tokens（%.1f%%）",
			beforeCount, len(messages), afterSnap.Used, afterSnap.Percent*100)
		events.Warning(sink, msg, "context_manual_compressed")
	} else {
		hard := config.ContextHardPercent
		msg := fmt.Sprintf("上下文达到硬水位 %.0f%%（约 %d tokens），已自动压缩（本地规则）："+
			"%d → %d 条消息，现约 %d tokens（%.1f%%）",
			hard*100, beforeSnap.Used, beforeCount, len(messages), afterSnap.Used, afterSnap.Percent*100)
		events.Warning(sink, msg, "context_auto_compressed")
	}
	return messages
}

func injectHardReminder(sink events.Sink, messages []map[string]any, snap ContextSnapshot,
	sessionID, ovSessionID string, newHistory *[]map[string]any) []map[string]any {
	hintMsg := map[string]any{"role": db.InsertUserRole, "content": buildHardHint(snap)}
	messages = append(messages, hintMsg)
	if newHistory != nil {
		*newHistory = append(*newHistory, hintMsg)
	}
	persist(sessionID, ovSessionID, []map[string]any{hintMsg})
	events.Warning(sink, fmt.Sprintf("上下文约 %.1f%%（%s/%s tokens）已达硬水位，已注入 compress_context 压缩指令",
		snap.Percent*100, formatTokens(snap.Used), formatTokens(snap.Limit)), "context_hard_watermark")
	return messages
}

// maybeAutoCompress 硬水位检查点处理，返回 updated messages 与 "compressed" / "reminded" / "pruned" / ""。
func maybeAutoCompress(sink events.Sink, messages []map[string]any, usage *Usage, sessionID, ovSessionID string,
	newHistory *[]map[string]any, extraMessages []map[string]any, state *hardState, allowRemind bool) ([]map[string]any, string) {
	snap := snapshotForContext(messages, usage, extraMessages)
	if !hardDue(snap) {
		return messages, ""
	}
	if state == nil {
		state = &hardState{}
	}
	if config.ContextPruneToolOnHard {
		changed := pruneToolResults(messages, config.ContextKeepToolChars, nil)
		if changed > 0 {
			events.Warning(sink, fmt.Sprintf("硬水位先裁剪了 %d 条超长工具结果", changed), "context_pruned")
			est := snapshotForContext(messages, nil, nil)
			if !hardDue(est) {
				return messages, "pruned"
			}
		}
	}
	if !state.Reminded && allowRemind {
		messages = injectHardReminder(sink, messages, snap, sessionID, ovSessionID, newHistory)
		state.Reminded = true
		return messages, "reminded"
	}
	limit := config.ContextLocalCompressMaxRetries
	if limit > 0 && state.LocalCompressCount >= limit {
		events.Warning(sink, fmt.Sprintf("本地兜底压缩已达上限（%d 次），跳过", limit), "context_auto_compress_capped")
		return messages, ""
	}
	summary := buildLocalSummary(messages, &snap)
	if strings.TrimSpace(summary) == "" {
		return messages, ""
	}
	messages = compressMessages(sink, messages, summary, "auto", &snap, sessionID, ovSessionID,
		newHistory, "local", true)
	state.Reminded = false
	state.LocalCompressCount++
	return messages, "compressed"
}

func stripHandoffTags(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, db.HandoffOpen) {
		text = strings.TrimSpace(text[len(db.HandoffOpen):])
	}
	if strings.HasSuffix(text, db.HandoffClose) {
		text = strings.TrimRightFunc(text[:len(text)-len(db.HandoffClose)], unicode.IsSpace)
	}
	return text
}

func findCompressHandoff(toolResults []map[string]any, sessionID string) string {
	var explicit map[string]any
	legacyUID := ""
	for _, tr := range toolResults {
		if tr == nil {
			continue
		}
		if role, _ := tr["role"].(string); role != "tool" {
			continue
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(stringOf(tr["content"])), &env); err != nil {
			continue
		}
		if env == nil {
			continue
		}
		if status, _ := env["status"].(string); status != "ok" {
			continue
		}
		result, _ := env["result"].(map[string]any)
		if result == nil {
			continue
		}
		if truthyAny(result["requested_compress"]) || truthyAny(result["compress_requested"]) {
			explicit = result
		} else if truthyAny(result["saved"]) && stringOf(result["uid"]) != "" {
			if _, hasVersion := result["summary_version"]; !hasVersion {
				legacyUID = stringOf(result["uid"])
			}
		}
	}
	if explicit != nil {
		text := ""
		threadID := stringOf(explicit["thread_id"])
		version := intOf(explicit["summary_version"])
		if threadID != "" && version != 0 {
			if row, ok := db.GetSummaryVersion(threadID, version); ok && row != nil {
				text = row.Content
			}
		}
		if text == "" {
			uidVal := stringOf(explicit["summary_uid"])
			if uidVal == "" {
				uidVal = stringOf(explicit["uid"])
			}
			if uidVal != "" {
				if content, ok := db.GetMessageContent(uidVal); ok && content != "" {
					text = content
				} else if content := tools.LastSavedText(uidVal, sessionID); content != "" {
					text = content
				}
			}
		}
		if text != "" {
			if stripped := stripHandoffTags(text); stripped != "" {
				return stripped
			}
		}
	}
	if legacyUID == "" {
		return ""
	}
	text := ""
	if content, ok := db.GetMessageContent(legacyUID); ok && content != "" {
		text = content
	} else if content := tools.LastSavedText(legacyUID, sessionID); content != "" {
		text = content
	}
	if text == "" {
		return ""
	}
	return stripHandoffTags(text)
}

func injectBackground(sink events.Sink, messages []map[string]any, sessionID, ovSessionID string,
	newHistory *[]map[string]any) []map[string]any {
	bg := notify.Take(sessionID)
	if bg == "" {
		return messages
	}
	msg := map[string]any{"role": db.InsertUserRole, "content": bg}
	messages = append(messages, msg)
	if newHistory != nil {
		*newHistory = append(*newHistory, msg)
	}
	persist(sessionID, ovSessionID, []map[string]any{msg})
	events.Warning(sink, "已注入后台任务状态更新", "background_task")
	return messages
}

// ChatCompletionWithTools 工具调用循环（协议无关）
func ChatCompletionWithTools(ctx context.Context, messages []map[string]any, sink events.Sink, sessionID, ovSessionID string) (
	content, reasoning string, total *Usage, assistantMsg map[string]any, allToolResults, newHistoryMsgs []map[string]any, err error,
) {
	messages = injectBackground(sink, messages, sessionID, ovSessionID, nil)
	hardState := &hardState{}
	var earlyHistory []map[string]any
	messages, _ = attachTodoBlock(messages, sessionID, ovSessionID, nil)
	messages, _ = maybeAutoCompress(sink, messages, nil, sessionID, ovSessionID, &earlyHistory, nil, hardState, true)

	res, err := StreamLLM(ctx, messages, sink, sessionID)
	if err != nil {
		return "", "", nil, nil, nil, nil, err
	}
	usage := res.Usage
	total = setContextMetrics(AddUsage(total, usage), usage)
	var webSearchCalls []map[string]any
	for _, oi := range res.OutputItems {
		if t, _ := oi["type"].(string); t == "web_search_call" {
			webSearchCalls = append(webSearchCalls, oi)
		}
	}
	assistantMsg = BuildAssistantMsg(res.Content, res.Reasoning, res.ToolCalls, res.OutputItems)
	content, reasoning = res.Content, res.Reasoning

	// 无工具调用 → 直接返回最终回答（先落库，避免简单问答的回复丢失）
	if len(res.ToolCalls) == 0 && len(webSearchCalls) == 0 {
		persist(sessionID, ovSessionID, []map[string]any{assistantMsg})
		noToolHistory := append(append([]map[string]any{}, earlyHistory...), assistantMsg)
		source := append(append([]map[string]any{}, messages...), assistantMsg)
		updatedSource, action := maybeAutoCompress(sink, source, usage, sessionID, ovSessionID,
			&noToolHistory, nil, hardState, false)
		if action == "compressed" {
			messages = updatedSource
		} else if action != "pruned" {
			messages = maybeContextHint(sink, messages, usage, sessionID, ovSessionID, &noToolHistory, nil)
		}
		return content, reasoning, total, assistantMsg, nil, noToolHistory, nil
	}

	allToolResults = []map[string]any{}
	newHistoryMsgs = append([]map[string]any{}, earlyHistory...)
	toolRounds := 0
	forcedFinal := false
	for len(res.ToolCalls) > 0 || len(webSearchCalls) > 0 {
		toolRounds++
		if config.MaxToolRounds > 0 && toolRounds > config.MaxToolRounds {
			// 0 = 不限制，只有设了正数上限才强制收尾
			forcedFinal = true
			break
		}
		events.ToolRound(sink, toolRounds, len(res.ToolCalls), len(webSearchCalls))

		toolResults := tools.ProcessToolCalls(ctx, sink, res.ToolCalls)
		allToolResults = append(allToolResults, toolResults...)
		newHistoryMsgs = append(newHistoryMsgs, assistantMsg)
		newHistoryMsgs = append(newHistoryMsgs, toolResults...)
		messages = append(messages, assistantMsg)
		messages = append(messages, toolResults...)
		persist(sessionID, ovSessionID, append([]map[string]any{assistantMsg}, toolResults...))

		// ---- 插话落地：只能在整批工具结果之后 ----
		if turn := interject.FromContext(ctx); turn != nil {
			if pending := turn.Drain(); len(pending) > 0 {
				for _, it := range pending {
					imsg := map[string]any{"role": db.InsertUserRole, "content": interject.Wrap(it.Text)}
					messages = append(messages, imsg)
					newHistoryMsgs = append(newHistoryMsgs, imsg)
					persist(sessionID, ovSessionID, []map[string]any{imsg})
					turn.Ack(it)
					events.Interject(sink, it.ID, it.Text, turn.ID)
				}
				toolRounds = 0
			}
		}

		// ---- 后台事件：轮中完成的任务状态更新 ----
		messages = injectBackground(sink, messages, sessionID, ovSessionID, &newHistoryMsgs)

		// ---- 模型主动 compress_context：当前轮内立即生效 ----
		manualSummary := findCompressHandoff(toolResults, sessionID)
		compressed := false
		hardAction := ""
		stepExtra := append([]map[string]any{}, toolResults...)
		if manualSummary != "" {
			manualSnap := snapshotForContext(messages, usage, nil)
			messages = compressMessages(sink, messages, manualSummary, "manual", &manualSnap,
				sessionID, ovSessionID, &newHistoryMsgs, "manual", false)
			compressed = true
			hardState.Reminded = false
			hardState.LocalCompressCount = 0
		} else {
			// todo 状态若在本轮工具调用中变化，下一次模型请求前追加一个新的独立块
			var todoNew map[string]any
			messages, todoNew = attachTodoBlock(messages, sessionID, ovSessionID, nil)
			if todoNew != nil {
				stepExtra = append(stepExtra, todoNew)
			}
			messages, hardAction = maybeAutoCompress(sink, messages, usage, sessionID, ovSessionID,
				&newHistoryMsgs, stepExtra, hardState, true)
			if hardAction == "compressed" {
				compressed = true
			}
		}
		if compressed {
			// 替换后旧 usage 已不再代表新上下文，重置基线，等下一次响应重新计算
			usage = nil
			messages, _ = attachTodoBlock(messages, sessionID, ovSessionID, nil)
		} else if hardAction != "reminded" && hardAction != "pruned" {
			messages = maybeContextHint(sink, messages, usage, sessionID, ovSessionID,
				&newHistoryMsgs, stepExtra)
		}

		// ---- 每步召回 ----
		if config.OVInject == "step" || config.OVInject == "both" {
			if stepRecall := recall.OpenVikingLoadContext(messages, sessionID); stepRecall != "" {
				recallMsg := map[string]any{"role": db.InsertUserRole, "content": recall.WrapRecallBlock(stepRecall)}
				messages = append(messages, recallMsg)
				persist(sessionID, ovSessionID, []map[string]any{recallMsg})
			}
		}

		// ---- 工具轮数软提醒 ----
		if hint := config.ToolRoundsHint; hint > 0 && toolRounds >= hint && toolRounds%hint == 0 {
			hintMsg := map[string]any{"role": db.InsertUserRole, "content": toolRoundsHintMsg(toolRounds)}
			events.Warning(sink, fmt.Sprintf("工具调用已 %d 轮，提示模型可先总结", toolRounds), "tool_rounds_hint")
			messages = append(messages, hintMsg)
			newHistoryMsgs = append(newHistoryMsgs, hintMsg)
			persist(sessionID, ovSessionID, []map[string]any{hintMsg})
		}

		events.Continuing(sink, toolRounds)
		res, err = StreamLLM(ctx, messages, sink, sessionID)
		if err != nil {
			return "", "", total, nil, allToolResults, newHistoryMsgs, err
		}
		usage = res.Usage
		total = setContextMetrics(AddUsage(total, res.Usage), res.Usage)
		webSearchCalls = nil
		for _, oi := range res.OutputItems {
			if t, _ := oi["type"].(string); t == "web_search_call" {
				webSearchCalls = append(webSearchCalls, oi)
			}
		}
		assistantMsg = BuildAssistantMsg(res.Content, res.Reasoning, res.ToolCalls, res.OutputItems)
		content, reasoning = res.Content, res.Reasoning
	}

	if forcedFinal {
		forceMsg := map[string]any{"role": db.InsertUserRole, "content": forceFinalWarning}
		events.Warning(sink, "工具调用次数已达上限，强制基于已有结果给出最终回答", "max_tool_rounds")
		messages = append(messages, forceMsg)
		persist(sessionID, ovSessionID, []map[string]any{forceMsg})
		var action string
		messages, action = maybeAutoCompress(sink, messages, usage, sessionID, ovSessionID,
			&newHistoryMsgs, []map[string]any{forceMsg}, hardState, true)
		if action == "compressed" {
			usage = nil
		}
		if config.OVInject == "step" || config.OVInject == "both" {
			if stepRecall := recall.OpenVikingLoadContext(messages, sessionID); stepRecall != "" {
				recallMsg := map[string]any{"role": db.InsertUserRole, "content": recall.WrapRecallBlock(stepRecall)}
				messages = append(messages, recallMsg)
				persist(sessionID, ovSessionID, []map[string]any{recallMsg})
			}
		}
		res, err = StreamLLM(ctx, messages, sink, sessionID)
		if err != nil {
			return "", "", total, nil, allToolResults, newHistoryMsgs, err
		}
		usage = res.Usage
		total = setContextMetrics(AddUsage(total, res.Usage), res.Usage)
		assistantMsg = BuildAssistantMsg(res.Content, res.Reasoning, res.ToolCalls, res.OutputItems)
		content, reasoning = res.Content, res.Reasoning
		newHistoryMsgs = append(newHistoryMsgs, forceMsg)
	}

	// 落库前剥离孤儿工具调用
	hadCalls := false
	if tcs, ok := assistantMsg["tool_calls"].([]map[string]any); ok && len(tcs) > 0 {
		hadCalls = true
	}
	hasOrphanItem := false
	if items, ok := assistantMsg["output_items"].([]map[string]any); ok {
		for _, it := range items {
			if t, _ := it["type"].(string); t == "function_call" {
				hasOrphanItem = true
				break
			}
		}
	}
	assistantMsg = db.StripToolCalls(assistantMsg)
	if hadCalls || hasOrphanItem {
		events.Warning(sink, "最终轮模型仍请求调用工具，已剥离该调用以保证历史可重放", "orphan_tool_calls")
	}
	newHistoryMsgs = append(newHistoryMsgs, assistantMsg)
	persist(sessionID, ovSessionID, []map[string]any{assistantMsg})
	messages, action := maybeAutoCompress(sink, messages, usage, sessionID, ovSessionID,
		&newHistoryMsgs, nil, hardState, false)
	if action != "compressed" && action != "pruned" {
		messages = maybeContextHint(sink, messages, usage, sessionID, ovSessionID,
			&newHistoryMsgs, nil)
	}
	_ = messages
	return content, reasoning, total, assistantMsg, allToolResults, newHistoryMsgs, nil
}
