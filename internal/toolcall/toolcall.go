// Package toolcall 兼容两种工具调用（tool_call）数据结构。
//
// Chat Completions 流式接口返回的是 OpenAI 嵌套形式：
//
//	{"id":"call_x","type":"function","function":{"name":"shell","arguments":"{...}"}}
//
// 而 go-shell 内部累积 / 入库的是扁平形式：
//
//	{"id":"call_x","name":"shell","arguments":"{...}"}
//
// 之前回传历史消息时只按嵌套形式取值，扁平格式会得到 name=null、arguments=""，
// 上游（LiteLLM / OpenAI 兼容网关）直接报 “expected string, received null”。
// 这里统一取值，两种形式都支持。
package toolcall

// name 从嵌套或扁平结构中取工具名。
func Name(tc map[string]any) string {
	if tc == nil {
		return ""
	}
	if fn, ok := tc["function"].(map[string]any); ok {
		if n, _ := fn["name"].(string); n != "" {
			return n
		}
	}
	n, _ := tc["name"].(string)
	return n
}

// ID 取调用 id（两种形式都在顶层）。
func ID(tc map[string]any) string {
	if tc == nil {
		return ""
	}
	if cid, _ := tc["id"].(string); cid != "" {
		return cid
	}
	cid, _ := tc["call_id"].(string)
	return cid
}

// RawArguments 取参数原始值（可能是 string，也可能是已解析的 map）。
func RawArguments(tc map[string]any) any {
	if tc == nil {
		return nil
	}
	if fn, ok := tc["function"].(map[string]any); ok {
		if v, ok := fn["arguments"]; ok && v != nil {
			return v
		}
	}
	return tc["arguments"]
}

// Arguments 取参数字符串形式（用于回传给上游）。
func Arguments(tc map[string]any) string {
	s, _ := RawArguments(tc).(string)
	return s
}
