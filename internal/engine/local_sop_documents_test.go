package engine

import (
	"testing"

	"agentflow/internal/domain"
)

func TestLocalSOPDocumentInputsUseApprovedWorkspaceArtifacts(t *testing.T) {
	run := domain.Run{
		ID: "run-123", WorkflowID: domain.LocalSOPDocumentWorkflow,
		Nodes: map[string]*domain.NodeRun{
			"outline": {Status: "succeeded", Attempt: 2}, "scope": {Status: "succeeded", Attempt: 1},
			"architecture": {Status: "succeeded", Attempt: 2}, "design-accept": {Status: "succeeded", Attempt: 2},
		},
	}
	appendArtifact(&run, "outline", 1, "research", "research.md", "text/markdown", []byte("rejected optional research"))
	appendArtifact(&run, "outline", 2, "outline", "outline.md", "text/markdown", []byte("approved outline"))
	appendArtifact(&run, "architecture", 2, "design", "design.md", "text/markdown", []byte("workspace design"))
	appendArtifact(&run, "design-accept", 1, "design", "design.md", "text/markdown", []byte("legacy design from an older approval"))
	assertDesign := func(want string) {
		t.Helper()
		var designs []string
		for _, item := range localSOPArtifactInputs(run, run.Artifacts) {
			if item.Name == "design" {
				designs = append(designs, item.Content)
			}
			if item.Name == "research" {
				t.Fatal("rejected optional research reached downstream")
			}
		}
		if len(designs) != 1 || designs[0] != want {
			t.Fatalf("downstream designs = %v, want %q", designs, want)
		}
	}
	assertDesign("workspace design")
	appendArtifact(&run, "design-accept", 2, "design", "design.md", "text/markdown", []byte("previously approved Mac design"))
	assertDesign("previously approved Mac design")
}
