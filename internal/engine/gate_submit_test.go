package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/locale"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestApplyGateResultDistinguishesTerminalDecisions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		decision     string
		rejectTarget string
		action       string
		rework       bool
		hasError     bool
	}{
		{decision: "pass"},
		{decision: "rework", rejectTarget: "implement", action: "reject", rework: true, hasError: true},
		{decision: "fail", action: "fail", hasError: true},
		{decision: "human", action: "human", hasError: true},
	}
	for _, tt := range tests {
		t.Run(tt.decision, func(t *testing.T) {
			err, action, rework := applyGateResult(&domain.GateResult{Decision: tt.decision, Reason: "reason"}, domain.WorkflowNode{RejectTo: tt.rejectTarget})
			if (err != nil) != tt.hasError || action != tt.action || rework != tt.rework {
				t.Fatalf("err=%v action=%q rework=%v", err, action, rework)
			}
		})
	}
}

func TestQAGateReworkRoutesSelectedBranches(t *testing.T) {
	for _, tc := range []struct {
		name       string
		targets    []string
		disabled   []string
		decision   string
		reviewUsed bool
		confirm    bool
		failed     bool
	}{
		{name: "backend", targets: []string{"backend"}, decision: "rework,pass"},
		{name: "both", targets: []string{"backend", "frontend"}, decision: "rework,pass"},
		{name: "reviews already used their budgets", targets: []string{"backend", "frontend"}, decision: "rework,pass", reviewUsed: true},
		{name: "disabled target", targets: []string{"backend", "frontend"}, disabled: []string{"frontend", "frontend-review"}, decision: "rework", failed: true},
		{name: "confirm after QA budget exhausted", targets: []string{"backend", "frontend"}, decision: "rework,rework,pass", confirm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := repo.OpenTest()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			putAgent := func(id, prompt string) {
				t.Helper()
				if err := s.PutAgent(domain.AgentDefinition{ID: id, Name: id, ExecutorID: "mock", Prompt: prompt}); err != nil {
					t.Fatal(err)
				}
			}
			putAgent("implement-role", "[[mock:gate=pass]]")
			qaPrompt := "[[mock:gate=" + tc.decision + "]][[mock:reason=contract regression]][[mock:finding=blocking|interface mismatch|check integration report]]"
			for _, target := range tc.targets {
				qaPrompt += "[[mock:rework-target=" + target + "]]"
			}
			putAgent("qa-role", qaPrompt)
			if tc.reviewUsed {
				putAgent("review-role", "[[mock:gate=rework,pass]]")
			}
			workflow := domain.WorkflowDefinition{ID: "qa-rework", Name: "QA rework", SandboxProfileID: "test-native", Tags: []string{domain.SelectableWorkflowNodesTag}}
			for _, id := range []string{"backend", "backend-review", "frontend", "frontend-review"} {
				node := domain.WorkflowNode{ID: id, Name: id, Type: "agent", AgentID: "implement-role"}
				if target, review := strings.CutSuffix(id, "-review"); review && tc.reviewUsed {
					node.AgentID, node.RejectTo, node.MaxReworks = "review-role", target, 1
				}
				workflow.Nodes = append(workflow.Nodes, node)
			}
			workflow.Nodes = append(workflow.Nodes,
				domain.WorkflowNode{ID: "qa", Name: "QA", Type: "agent", AgentID: "qa-role", MaxAttempts: 1, MaxReworks: 1, ReworkTargets: []string{"backend", "frontend"}},
				domain.WorkflowNode{ID: "accept", Name: "Accept", Type: "approval"},
			)
			for _, edge := range [][2]string{{"backend", "backend-review"}, {"frontend", "frontend-review"}, {"backend-review", "qa"}, {"frontend-review", "qa"}, {"qa", "accept"}} {
				workflow.Edges = append(workflow.Edges, domain.WorkflowEdge{ID: edge[0], Source: edge[0], Target: edge[1], When: "success"})
			}
			workflow, err = workflow.SelectNodes(tc.disabled)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.PutWorkflow(workflow); err != nil {
				t.Fatal(err)
			}
			e := New(s, runtime.NewManager(t.TempDir()))
			run, err := e.Start(workflow.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			if tc.failed {
				waitFor(t, s, run.ID, "failed")
				current, _ := s.Run(run.ID)
				if current.Nodes["backend"].Attempt != 1 || current.Nodes["frontend"] != nil || !strings.Contains(current.Nodes["qa"].Error, `invalid rework target "frontend"`) {
					t.Fatalf("invalid target changed the run: %+v", current.Nodes)
				}
				return
			}
			waitFor(t, s, run.ID, "waiting")
			current, _ := s.Run(run.ID)
			for _, side := range []string{"backend", "frontend"} {
				wantAttempts := 1
				if tc.reviewUsed {
					wantAttempts++
				}
				wantQAReworks := 0
				if slices.Contains(tc.targets, side) {
					wantAttempts++
					wantQAReworks++
					if !strings.Contains(current.Nodes[side].Feedback, "check integration report") {
						t.Fatalf("%s did not receive QA evidence: %+v", side, current.Nodes[side])
					}
				}
				if current.Nodes[side].Attempt != wantAttempts || current.Nodes[side+"-review"].Attempt != wantAttempts || current.Nodes[side].ReworkCount != wantAttempts-1 || current.Nodes[side].ReworksByGate["qa"] != wantQAReworks || fixedReworkCount(current.Nodes[side]) != wantAttempts-1-wantQAReworks {
					t.Fatalf("incorrect attempts for %s: implement=%+v review=%+v", side, current.Nodes[side], current.Nodes[side+"-review"])
				}
			}
			qa, accept := current.Nodes["qa"], current.Nodes["accept"]
			if tc.confirm {
				if qa.Status != "waiting_approval" || qa.Attempt != 2 || accept.Status != "pending" {
					t.Fatalf("expected manual intervention after one rework: qa=%+v accept=%+v", qa, accept)
				}
				if err := e.Approve(run.ID, "qa", ""); err == nil {
					t.Fatal("generic approval bypassed a QA rework proposal")
				}
				request := domain.RejectRequest{NodeID: "qa", UseSuggestedTargets: true, Context: "retain test evidence"}
				if err := e.Reject(run.ID, request, NodeExpectation{NodeID: "qa", Status: qa.Status, Attempt: 1}); err == nil {
					t.Fatal("stale approval accepted")
				}
				if err := e.Reject(run.ID, request, NodeExpectation{NodeID: "qa", Status: qa.Status, Attempt: qa.Attempt}); err != nil {
					t.Fatal(err)
				}
				resumed := waitRun(t, s, run.ID, 30*time.Second, func(r domain.Run) bool {
					return r.Status == "waiting" && r.Nodes["accept"].Status == "waiting_approval"
				})
				for _, side := range tc.targets {
					implementation := resumed.Nodes[side]
					if implementation.Attempt != 3 || resumed.Nodes[side+"-review"].Attempt != 3 || !strings.Contains(implementation.Feedback, request.Context) {
						t.Fatalf("%s did not rerun with confirmed instructions: %+v", side, implementation)
					}
				}
				if resumed.Nodes["qa"].Attempt != 3 {
					t.Fatalf("confirmation should run QA once after the fixes: %+v", resumed.Nodes["qa"])
				}
			} else if qa.Status != "succeeded" || qa.Attempt != 2 || accept.Status != "waiting_approval" {
				t.Fatalf("expected QA to rerun and then wait for acceptance: qa=%+v accept=%+v", qa, accept)
			}
		})
	}
}

func TestApplyGateResultDegradesReworkWithoutTarget(t *testing.T) {
	t.Parallel()
	err, action, rework := applyGateResult(&domain.GateResult{Decision: "rework", Reason: "upstream must fix inputs"}, domain.WorkflowNode{})
	if err == nil || action != "fail" || rework {
		t.Fatalf("rework without rejectTo must degrade to fail: err=%v action=%q rework=%v", err, action, rework)
	}
	if !strings.Contains(err.Error(), "no rework target") || !strings.Contains(err.Error(), "upstream must fix inputs") {
		t.Fatalf("degraded error should explain the missing target and keep the agent reason: %v", err)
	}
}

func TestSubmitGateInstructionExplainsReworkAvailability(t *testing.T) {
	t.Parallel()
	withTarget := appendSubmitGateInstruction(locale.Chinese, "task", "implement", false)
	for _, want := range []string{"pass", "rework", "fail", "human", "implement"} {
		if !strings.Contains(withTarget, want) {
			t.Fatalf("instruction missing %q:\n%s", want, withTarget)
		}
	}
	withoutTarget := appendSubmitGateInstruction(locale.Chinese, "task", "", false)
	if !strings.Contains(withoutTarget, "rework：本节点没有配置返工目标，不可选择") {
		t.Fatalf("missing no-target warning:\n%s", withoutTarget)
	}
}

func TestSubmitGateRetryInstructionCoversCursor(t *testing.T) {
	t.Parallel()
	retry := appendSubmitGateInstruction(locale.Chinese, "请从刚才中断的位置继续执行。", "", true)
	for _, want := range []string{"agentflow-gate-submit_gate_result", "不要根据进程命令行有没有 --mcp-config 判断工具是否存在"} {
		if !strings.Contains(retry, want) {
			t.Fatalf("retry instruction missing %q:\n%s", want, retry)
		}
	}
	if first := appendSubmitGateInstruction(locale.Chinese, "task", "", false); !strings.Contains(first, "agentflow-gate-submit_gate_result") {
		t.Fatalf("instruction missing the Cursor tool name:\n%s", first)
	}
}

func TestEnglishGateInstructionSupportsRetryAndRework(t *testing.T) {
	t.Parallel()
	for _, retry := range []bool{false, true} {
		prompt := appendSubmitGateInstruction(locale.English, "Check this work item", "implement", retry)
		for _, want := range []string{"submit_gate_result", "actionRequired", "route", "English"} {
			if locale.ContainsHan(prompt) || !strings.Contains(prompt, want) {
				t.Fatalf("gate prompt with retry=%v is missing %q: %s", retry, want, prompt)
			}
		}
	}
}

func TestReadGateResultRequiresHumanAction(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	path := ".agentflow/gate-results/human/attempt-1.json"
	target := filepath.Join(workspace, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"decision":"human","reason":"evidence is ambiguous"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readGateResult(workspace, path); err == nil || !strings.Contains(err.Error(), "actionRequired") {
		t.Fatalf("human result without requested action must fail validation: %v", err)
	}
	if err := os.WriteFile(target, []byte(`{"decision":"human","reason":"evidence is ambiguous","actionRequired":"confirm whether the exception is acceptable"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := readGateResult(workspace, path)
	if err != nil || result.ActionRequired == "" {
		t.Fatalf("valid human result=%+v err=%v", result, err)
	}
	if err := os.WriteFile(target, []byte(`{"decision":"rework","reason":"send it back","route":"small"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readGateResult(workspace, path); err == nil || !strings.Contains(err.Error(), "route is only valid") {
		t.Fatalf("rework route must fail validation: %v", err)
	}
}
