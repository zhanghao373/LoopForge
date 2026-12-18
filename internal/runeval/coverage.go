package runeval

import (
	"slices"
	"sort"
	"strings"
	"time"

	"agentflow/internal/domain"
)

// A single tool call may produce start/progress/finish and error notifications.
// Without a stable ID, leave legacy event counts intact and flag the uncertainty.
type callKey struct {
	node, session, id string
	attempt           int
}

func toolFailed(ev domain.TelemetryEvent) bool {
	return ev.Level == "error" || ev.Error != nil || ev.Phase == "error" || (ev.Tool != nil && ev.Tool.Success != nil && !*ev.Tool.Success)
}

func mergeCall(calls map[callKey]domain.TelemetryEvent, ev domain.TelemetryEvent) bool {
	id := ev.ToolCallID
	if id == "" && ev.Tool != nil {
		id = ev.Tool.CallID
	}
	if id == "" {
		return false
	}
	session := ev.SessionID
	if session == "" {
		session = ev.Context.SessionID
	}
	key := callKey{ev.NodeID, session, id, ev.Context.Attempt}
	prev, exists := calls[key]
	if !exists {
		prev = ev
	}
	if ev.Tool != nil && ev.Tool.Name != "" {
		prev.Tool = ev.Tool
	}
	if toolFailed(ev) {
		prev.Level = "error"
	}
	prev.Phase = "finish"
	calls[key] = prev
	return true
}

func hasUsage(u domain.TokenUsage) bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.TotalTokens > 0 || u.CacheReadTokens > 0 || u.CacheWriteTokens > 0
}

// Union of recorded spans. Do not impute missing terminal timestamps.
func activeTime(run domain.Run) (int64, int) {
	var spans [][2]time.Time
	for _, n := range run.Nodes {
		if n == nil || n.StartedAt.IsZero() || !n.FinishedAt.After(n.StartedAt) {
			continue
		}
		spans = append(spans, [2]time.Time{n.StartedAt, n.FinishedAt})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0].Before(spans[j][0]) })
	var total time.Duration
	var end time.Time
	for _, s := range spans {
		if !s[1].After(end) {
			continue
		}
		if end.After(s[0]) {
			s[0] = end
		}
		total += s[1].Sub(s[0])
		end = s[1]
	}
	return total.Milliseconds(), len(spans)
}

// Bound the prompt, keep both ends and reserve space for late decisions.
// The digest remains chronological and does not duplicate entries.
func sampleDigest(events []domain.TelemetryEvent, indices []int) []domain.RunEvalDigestEvent {
	if len(indices) > maxDigestEvents {
		kept := make(map[int]bool, maxDigestEvents)
		n := maxDigestEvents / 4
		for _, i := range indices[:n] {
			kept[i] = true
		}
		for _, i := range indices[len(indices)-n:] {
			kept[i] = true
		}
		for j := len(indices) - n - 1; j >= n && len(kept) < maxDigestEvents; j-- {
			i := indices[j]
			ev := events[i]
			if toolFailed(ev) || ev.Category == "error" || ev.Category == "verification" || ev.Category == "delivery" {
				kept[i] = true
			}
		}
		for _, i := range indices {
			if len(kept) >= maxDigestEvents {
				break
			}
			kept[i] = true
		}
		indices = indices[:0]
		for i := range kept {
			indices = append(indices, i)
		}
		sort.Ints(indices)
	}
	var out []domain.RunEvalDigestEvent
	for _, i := range indices {
		out = append(out, digestEvent(events[i]))
	}
	return out
}

// Only the stock rubric can be narrowed. Never let the model choose its denominator.
func ObservedPolicy(p domain.RunEvalPolicy, facts domain.RunEvalFacts) (domain.RunEvalPolicy, string) {
	p = domain.EffectiveRunEvalPolicy(p)
	if !slices.Equal(p.Dimensions, domain.DefaultRunEvalPolicy().Dimensions) {
		return p, ""
	}
	var included []domain.RunEvalDimension
	var skipped []string
	for _, d := range p.Dimensions {
		missing := false
		switch d.ID {
		case "tokens":
			missing = !facts.Coverage.TokenUsageReported
		case "tools":
			missing = facts.Coverage.ToolEvents == 0 && facts.ToolCalls == 0 && !slices.ContainsFunc(facts.Nodes, func(n domain.RunEvalNodeFact) bool { return n.ToolCalls > 0 })
		case "latency":
			missing = facts.Coverage.TimedNodes == 0 && facts.WallDurationMs == 0
		}
		if missing {
			skipped = append(skipped, d.Name)
		} else {
			included = append(included, d)
		}
	}
	p.Dimensions = included
	if len(skipped) == 0 {
		return p, ""
	}
	return p, "缺少观测，未计分的维度为" + strings.Join(skipped, "、") + "。总分按其余维度的原权重折算，跨运行比较需核对评分范围。"
}
