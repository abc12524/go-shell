package llm

import (
	"testing"

	"go-shell/internal/config"
)

func TestContextSnapshot(t *testing.T) {
	old := config.ContextWindowTokens
	t.Cleanup(func() { config.ContextWindowTokens = old })
	config.ContextWindowTokens = 1_000_000
	snap := contextSnapshot(120_000, 4_000, 0)
	if snap.Used != 124_000 || snap.Limit != 1_000_000 {
		t.Fatalf("快照不符：%+v", snap)
	}
	if snap.Percent < 0.1239 || snap.Percent > 0.1241 {
		t.Fatalf("percent=%v", snap.Percent)
	}
}

func TestContextHintDue(t *testing.T) {
	oldT, oldS := config.ContextCompactThreshold, config.ContextCompactRepeatStep
	t.Cleanup(func() { config.ContextCompactThreshold, config.ContextCompactRepeatStep = oldT, oldS })
	config.ContextCompactThreshold = 0.30
	config.ContextCompactRepeatStep = 0.10

	hint := map[string]any{"role": "insert_user", "content": buildContextHint(ContextSnapshot{Used: 310_000, Limit: 1_000_000, Percent: 0.31})}
	if !contextHintDue(nil, ContextSnapshot{Used: 300_000, Limit: 1_000_000, Percent: 0.30}) {
		t.Fatal("首次达到阈值应提醒")
	}
	if contextHintDue([]map[string]any{hint}, ContextSnapshot{Used: 350_000, Limit: 1_000_000, Percent: 0.35}) {
		t.Fatal("涨幅不足 repeat step 不应重复提醒")
	}
	if !contextHintDue([]map[string]any{hint}, ContextSnapshot{Used: 410_000, Limit: 1_000_000, Percent: 0.41}) {
		t.Fatal("涨幅达到 repeat step 应再次提醒")
	}
}

func TestSetContextMetricsUsesLatestRequest(t *testing.T) {
	old := config.ContextWindowTokens
	t.Cleanup(func() { config.ContextWindowTokens = old })
	config.ContextWindowTokens = 1_000_000
	total := &Usage{PromptTokens: 999_999, CompletionTokens: 999}
	u := &Usage{PromptTokens: 300_000, CompletionTokens: 500}
	setContextMetrics(total, u)
	if total.ContextUsedTokens != 300_500 || total.ContextWindowTokens != 1_000_000 {
		t.Fatalf("上下文指标不符：%+v", total)
	}
	if total.ContextPercent < 0.3004 || total.ContextPercent > 0.3006 {
		t.Fatalf("context percent=%v", total.ContextPercent)
	}
}
