package llm

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"go-shell/internal/config"
	"go-shell/internal/db"
	"go-shell/internal/events"
)

// ContextSnapshot 当前上下文窗口占用快照。
type ContextSnapshot struct {
	Used    int64
	Limit   int64
	Percent float64
}

const contextHintTag = "context_budget"

var contextHintPctRe = regexp.MustCompile(`(?s)<` + contextHintTag + `>.*?([0-9]+(?:\.[0-9]+)?)%`)

// estimateTokens 粗略 token 估算：中英文混合按 3.5 字符/token 保守估计。
func estimateTokens(text string) int64 {
	n := utf8.RuneCountInString(text)
	if n <= 0 {
		return 1
	}
	return int64(float64(n)/3.5) + 1
}

// estimateMessagesTokens 估算一批尚未纳入 API usage 的消息。
func estimateMessagesTokens(msgs []map[string]any) int64 {
	var total int64
	for _, m := range msgs {
		b, err := json.Marshal(m)
		if err != nil {
			total += estimateTokens(fmt.Sprint(m))
			continue
		}
		total += estimateTokens(string(b))
	}
	return total
}

func contextSnapshot(promptTokens, completionTokens, extraTokens int64) ContextSnapshot {
	limit := int64(config.ContextWindowTokens)
	if limit <= 0 {
		limit = 1_000_000
	}
	used := promptTokens + completionTokens + extraTokens
	if used < 0 {
		used = 0
	}
	return ContextSnapshot{Used: used, Limit: limit, Percent: float64(used) / float64(limit)}
}

func lastHintPercent(messages []map[string]any) (float64, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		content, _ := messages[i]["content"].(string)
		if !strings.Contains(content, "<"+contextHintTag+">") {
			continue
		}
		m := contextHintPctRe.FindStringSubmatch(content)
		if len(m) == 2 {
			var pct float64
			if _, err := fmt.Sscanf(m[1], "%f", &pct); err == nil {
				return pct / 100, true
			}
		}
	}
	return 0, false
}

func contextHintDue(messages []map[string]any, snap ContextSnapshot) bool {
	threshold := config.ContextCompactThreshold
	if threshold <= 0 || snap.Percent < threshold {
		return false
	}
	last, ok := lastHintPercent(messages)
	if !ok {
		return true
	}
	return snap.Percent+1e-9 >= last+config.ContextCompactRepeatStep
}

func buildContextHint(snap ContextSnapshot) string {
	return fmt.Sprintf("<system-reminder>\n<%s>\n"+
		"上下文已占用模型窗口约 %.1f%%（%d / %d tokens），已达到 %.0f%% 压缩水位。\n"+
		"请优先调用 compress_context 把当前工作整理成交接文档；"+
		"压缩完成前不要再发起新的探索性工具调用。\n"+
		"</%s>\n</system-reminder>",
		contextHintTag, snap.Percent*100, snap.Used, snap.Limit,
		config.ContextCompactThreshold*100, contextHintTag)
}

// setContextMetrics 把最近一次请求的窗口水位挂到累计 usage 上，供末尾展示。
func setContextMetrics(total, usage *Usage) *Usage {
	if total == nil || usage == nil {
		return total
	}
	snap := contextSnapshot(usage.PromptTokens, usage.CompletionTokens, 0)
	total.ContextUsedTokens = snap.Used
	total.ContextWindowTokens = snap.Limit
	total.ContextPercent = snap.Percent
	return total
}

// maybeContextHint 达到水位时返回一条 insert_user 压缩提醒；同一水位带只提醒一次。
// 返回 nil 表示本轮不需要提醒；调用方负责把返回的消息追加进 messages/history。
func maybeContextHint(sink events.Sink, messages []map[string]any, usage *Usage,
	sessionID, ovSessionID string, extraMessages []map[string]any) map[string]any {
	if usage == nil || config.ContextCompactThreshold <= 0 {
		return nil
	}
	snap := contextSnapshot(usage.PromptTokens, usage.CompletionTokens,
		estimateMessagesTokens(extraMessages))
	if !contextHintDue(messages, snap) {
		return nil
	}
	hintMsg := map[string]any{"role": db.InsertUserRole, "content": buildContextHint(snap)}
	persist(sessionID, ovSessionID, []map[string]any{hintMsg})
	events.Warning(sink, fmt.Sprintf("上下文约 %.1f%%（%d/%d tokens），已提示模型调用 compress_context",
		snap.Percent*100, snap.Used, snap.Limit), "context_compact_hint")
	return hintMsg
}
