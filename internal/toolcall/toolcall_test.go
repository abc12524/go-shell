package toolcall

import "testing"

func TestNameNested(t *testing.T) {
	tc := map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "shell", "arguments": `{"a":1}`}}
	if got := Name(tc); got != "shell" {
		t.Fatalf("Name(nested)=%q", got)
	}
	if got := Arguments(tc); got != `{"a":1}` {
		t.Fatalf("Arguments(nested)=%q", got)
	}
	if got := ID(tc); got != "call_1" {
		t.Fatalf("ID(nested)=%q", got)
	}
}

func TestNameFlat(t *testing.T) {
	// chat 流式累积 / 入库的扁平格式：不能返回空 name（否则上游报 expected string, received null）
	tc := map[string]any{"id": "call_2", "name": "execute_system_command", "arguments": `{"command":"whoami"}`}
	if got := Name(tc); got != "execute_system_command" {
		t.Fatalf("Name(flat)=%q", got)
	}
	if got := Arguments(tc); got != `{"command":"whoami"}` {
		t.Fatalf("Arguments(flat)=%q", got)
	}
	if got := ID(tc); got != "call_2" {
		t.Fatalf("ID(flat)=%q", got)
	}
}

func TestEmptyAndNil(t *testing.T) {
	if got := Name(nil); got != "" {
		t.Fatalf("Name(nil)=%q", got)
	}
	if got := Arguments(map[string]any{}); got != "" {
		t.Fatalf("Arguments(empty)=%q", got)
	}
	if got := RawArguments(map[string]any{"arguments": map[string]any{"k": 1}}); got == nil {
		t.Fatal("RawArguments 应该返回原始值")
	}
}
