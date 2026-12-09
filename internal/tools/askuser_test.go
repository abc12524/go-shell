package tools

import (
	"encoding/json"
	"testing"
)

func decodeEnvelope(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("信封不是 JSON：%v %s", err, raw)
	}
	return out
}

func TestAskUserSingleAnswer(t *testing.T) {
	raw := AskUser(map[string]any{
		"question": "选一个",
		"options":  []any{"甲", "乙"},
		"answer":   "2",
	})
	body := decodeEnvelope(t, raw)
	if body["status"] != "ok" {
		t.Fatalf("status=%v raw=%s", body["status"], raw)
	}
	result, _ := body["result"].(map[string]any)
	if result["answer"] != "乙" || result["index"].(float64) != 2 {
		t.Fatalf("result=%v", result)
	}
}

func TestAskUserMultiQuestionBranch(t *testing.T) {
	followup := map[string]any{
		"question": "追问",
		"options":  []any{"继续", "停止"},
	}
	raw := AskUser(map[string]any{
		"questions": []any{
			map[string]any{
				"question": "主问题",
				"options": []any{
					map[string]any{"label": "需要", "value": "yes", "next": []any{followup}},
					"不需要",
				},
			},
			map[string]any{"question": "第二问", "options": []any{"一", "二"}},
		},
		"answers": []any{"1", "1", "2"},
	})
	body := decodeEnvelope(t, raw)
	if body["status"] != "ok" {
		t.Fatalf("status=%v raw=%s", body["status"], raw)
	}
	result, _ := body["result"].(map[string]any)
	if int(result["count"].(float64)) != 3 {
		t.Fatalf("count=%v", result["count"])
	}
	answers, _ := result["answers"].([]any)
	first, _ := answers[0].(map[string]any)
	if first["value"] != "yes" || first["followups"] == nil {
		t.Fatalf("first=%v", first)
	}
}

func TestSafeSkillName(t *testing.T) {
	for _, name := range []string{"ok", "ok_1", "ok.name", "a-b"} {
		if !safeSkillName(name) {
			t.Fatalf("%q 应合法", name)
		}
	}
	for _, name := range []string{"", ".", "..", "../x", "/x", `.x`} {
		if safeSkillName(name) {
			t.Fatalf("%q 应非法", name)
		}
	}
}
