package httpapi

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/runtime"
	"github.com/gin-gonic/gin"
)

func TestApprovalReviewConversationBindsTheCurrentGate(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	h, owner := workbenchFixture(t)
	h.engine = engine.New(h.repo, runtime.NewManagerWithLimit(t.TempDir(), 1))
	h.engine.ConfigureExecution("", "", time.Second, false)
	now := time.Now().UTC()
	artifact := domain.Artifact{ID: "contract-3", NodeID: "spec", Attempt: 3, Name: "contract", Path: "interface-contract.md", MediaType: "text/markdown", Content: "contract", CreatedAt: now}
	run := domain.Run{ID: "run-spec", Status: "waiting", WorkflowID: domain.LocalSOPDocumentWorkflow,
		ExecutionContext: domain.TelemetryContext{ProjectID: "workbench"},
		WorkflowSnapshot: domain.WorkflowDefinition{
			Nodes: []domain.WorkflowNode{{ID: "spec", Type: "agent"}, {ID: "review", Type: "approval"}, {ID: "design-accept", Type: "approval"}},
			Edges: []domain.WorkflowEdge{{Source: "spec", Target: "review", When: "success"}, {Source: "spec", Target: "design-accept", When: "success"}},
		},
		Nodes: map[string]*domain.NodeRun{
			"spec": {NodeID: "spec", Attempt: 3, Status: "succeeded"}, "review": {NodeID: "review", Attempt: 3, Status: "waiting_approval", FinishedAt: now},
			"design-accept": {NodeID: "design-accept", Attempt: 3, Status: "waiting_approval", FinishedAt: now},
		},
		Artifacts: []domain.Artifact{artifact},
	}
	if err := h.repo.PutRun(run); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.engine.RunWorkspace(run.ID), 0700); err != nil {
		t.Fatal(err)
	}
	open := func(node string) (int, []byte) {
		body, _ := json.Marshal(domain.HumanDecision{NodeID: node, Expected: &domain.NodeDecisionExpectation{Status: "waiting_approval", Attempt: 3}})
		c, w := workbenchContext(owner, "POST", "/api/runs/run-spec/review-conversation", bytes.NewBuffer(body))
		c.Params = gin.Params{{Key: "id", Value: run.ID}}
		h.approvalReviewConversation(c)
		return w.Code, w.Body.Bytes()
	}
	if status, body := open("design-accept"); status != 200 {
		t.Fatalf("sandbox design review did not open: %d %s", status, body)
	}
	status, body := open("review")
	if status != 200 {
		t.Fatalf("review did not open: %d %s", status, body)
	}
	var response struct{ SessionID string }
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	session, ok := h.repo.SharedAssistantSession(response.SessionID)
	if !ok || session.RunID != run.ID || session.ReviewNodeID != "review" || session.Mode() != domain.AssistantModeWorkspace || session.ProjectID != "workbench" {
		t.Fatalf("review not bound to its SOP workspace: %+v", session)
	}
	current, _ := h.repo.RunState(run.ID)
	if prompt, err := approvalReviewTurnContext(current, session); err != nil || !strings.Contains(prompt, "interface-contract.md") {
		t.Fatalf("review turn omitted its drafts: %q %v", prompt, err)
	}
	if err := h.engine.Approve(run.ID, "review", ""); err != nil {
		t.Fatal(err)
	}
	current, _ = h.repo.RunState(run.ID)
	if _, err := approvalReviewTurnContext(current, session); err == nil {
		t.Fatal("closed review allowed another turn")
	}
}
