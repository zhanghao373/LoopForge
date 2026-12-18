package runeval

import (
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
)

func TestDigestKeepsTerminalAndMiddleEvidence(t *testing.T) {
	run := domain.Run{}
	for i := 1; i <= 700; i++ {
		e := domain.TelemetryEvent{Sequence: int64(i), Category: "lifecycle"}
		switch i {
		case 451:
			e.Category = "verification"
		case 452:
			e.Category = "delivery"
		case 453:
			e.Level = "error"
		}
		run.Telemetry = append(run.Telemetry, e)
	}
	f := BuildFacts(run, domain.RunEvalCatalog{})
	if len(f.Digest) != 400 || f.Coverage.DigestEligible != 700 || f.Coverage.DigestOmitted != 300 {
		t.Fatal(f.Coverage)
	}
	keep := map[int64]bool{1: true, 451: true, 452: true, 453: true, 700: true}
	var last int64
	for _, ev := range f.Digest {
		if ev.Sequence <= last {
			t.Fatal("duplicate or unordered", ev.Sequence)
		}
		last = ev.Sequence
		delete(keep, last)
	}
	if len(keep) > 0 {
		t.Fatal("missing", keep)
	}
}

func TestCallsCountOnceWithinAttemptAndSession(t *testing.T) {
	run := domain.Run{}
	failed := false
	for i := 0; i < 3; i++ {
		ev := domain.TelemetryEvent{Category: "tool", NodeID: "agent", Name: "Read", ToolCallID: "a", Phase: "start", SessionID: "s"}
		if i == 1 {
			ev.Context.Attempt = 1
		}
		if i == 2 {
			ev.SessionID = "s2"
		}
		run.Telemetry = append(run.Telemetry, ev)
		ev.ToolCallID = ""
		ev.Tool = &domain.ToolObservation{Name: "Read", CallID: "a"}
		if i == 0 {
			ev.Tool.Success = &failed
		}
		ev.Phase = "finish"
		run.Telemetry = append(run.Telemetry, ev, ev)
	}
	run.Telemetry = append(run.Telemetry, domain.TelemetryEvent{Category: "tool", Name: "Write"})
	f := BuildFacts(run, domain.RunEvalCatalog{})
	if f.Coverage.ToolEvents != 10 || f.Coverage.ToolEventsWithoutID != 1 || len(f.ToolRepeats) != 1 || f.ToolRepeats[0].Count != 3 || f.ToolRepeats[0].Failed != 1 {
		t.Fatal(f.Coverage, f.ToolRepeats)
	}
}

func TestActiveExcludesOverlapGapsAndMissingTimes(t *testing.T) {
	at := func(i int64) time.Time { return time.Unix(i, 0) }
	run := domain.Run{Nodes: map[string]*domain.NodeRun{
		"a": {StartedAt: at(1), FinishedAt: at(5)},
		"b": {StartedAt: at(3), FinishedAt: at(8)},
		"c": {StartedAt: at(10), FinishedAt: at(11)},
		"d": {FinishedAt: at(13)},
		"e": {StartedAt: at(2), FinishedAt: at(4)},
	}}
	f := BuildFacts(run, domain.RunEvalCatalog{})
	if f.ExecDurationMs != 12000 || f.Coverage.ActiveMs != 8000 || f.Coverage.TimedNodes != 4 {
		t.Fatal(f.Coverage, f.ExecDurationMs)
	}
}

func TestObservedPolicyKeepsThresholdAndCustomDimensions(t *testing.T) {
	p := domain.DefaultRunEvalPolicy()
	p.Threshold = 75
	scoped, note := ObservedPolicy(p, domain.RunEvalFacts{})
	if note == "" || len(scoped.Dimensions) != 3 || scoped.Threshold != 75 || len(p.Dimensions) != 6 {
		t.Fatal(scoped, note)
	}
	prompt, _ := BuildPrompt(scoped, domain.RunEvalFacts{}, "")
	if strings.Contains(prompt, `"tokens":0`) || !strings.Contains(prompt, "digestOmitted") {
		t.Fatal(prompt)
	}
	score, _, err := domain.ScoreRunEvalDimensions(scoped, map[string]int{"control": 80, "recovery": 60, "delivery": 70})
	if err != nil || score != 73 {
		t.Fatal(err, score)
	}
	run := domain.Run{Nodes: map[string]*domain.NodeRun{"a": {ToolCalls: 1, Usage: domain.TokenUsage{OutputTokens: 1}, StartedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0)}}}
	full, note := ObservedPolicy(p, BuildFacts(run, domain.RunEvalCatalog{}))
	if note != "" || len(full.Dimensions) != 6 {
		t.Fatal(full, note)
	}
	p.Dimensions[2].Weight++
	custom, note := ObservedPolicy(p, domain.RunEvalFacts{})
	if note != "" || len(custom.Dimensions) != 6 || custom.Dimensions[2].Weight != 21 {
		t.Fatal(custom, note)
	}
}
