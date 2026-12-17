package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

func TestApprovalReviewPublishesOneVersionForBothDevelopmentBranches(t *testing.T) {
	for _, runner := range []bool{false, true} {
		name := "local"
		if runner {
			name = "runner"
		}
		for _, mode := range []string{"direct", "interaction", "leftover", "legacy-open", "legacy-approve", "legacy-conflict", "legacy-retry"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				e, store := newRecoveryEngine(t)
				e.ConfigureExecution("", "", time.Second, false)
				now := time.Now().UTC()
				wf := domain.WorkflowDefinition{
					ID: domain.LocalSOPDocumentWorkflow,
					Nodes: []domain.WorkflowNode{
						{ID: "spec", Type: "agent", ArtifactOutputs: []domain.ArtifactContract{{Name: "interface-contract", Path: "interface-contract.md"}}},
						{ID: "review", Type: "approval"}, {ID: "backend"}, {ID: "frontend"},
					},
					Edges: []domain.WorkflowEdge{{Source: "spec", Target: "review", When: "success"}, {Source: "review", Target: "backend", When: "success"}, {Source: "review", Target: "frontend", When: "success"}},
				}
				run := domain.Run{ID: "run-review", Status: "waiting", WorkflowID: wf.ID, WorkflowSnapshot: wf, CreatedAt: now, Nodes: map[string]*domain.NodeRun{
					"spec":    {NodeID: "spec", Attempt: 3, Status: "succeeded"},
					"review":  {NodeID: "review", Attempt: 3, ReworkCount: 2, Status: "waiting_approval", FinishedAt: now},
					"backend": {NodeID: "backend", Status: "pending"}, "frontend": {NodeID: "frontend", Status: "pending"},
				}}
				root := e.RunWorkspace(run.ID)
				if err := os.MkdirAll(filepath.Join(root, "sources", "backend"), 0700); err != nil {
					t.Fatal(err)
				}
				if runner {
					run.ExecutionContext = domain.TelemetryContext{ExecutionMode: domain.ExecutionModeRunner, ExecutionRunnerID: "mac", ExecutionPinned: true}
					e.WorkspaceCheckpointTransport = func(_ context.Context, _ domain.Run, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
						switch req.Operation {
						case domain.RunnerWorkspaceOperationArtifacts:
							paths, err := runtime.RestoreMissingWorkspaceArtifacts(root, req.ArtifactFiles)
							payload, _ := json.Marshal(map[string][]string{"restoredArtifacts": paths})
							return domain.RunnerWorkspaceResponse{Status: 200, Payload: payload}, err
						case domain.RunnerWorkspaceOperationFile:
							content, err := runtime.ReadApprovalReviewFile(root, req.Path)
							if errors.Is(err, fs.ErrNotExist) {
								return domain.RunnerWorkspaceResponse{Status: 404, Error: err.Error()}, nil
							}
							payload, _ := json.Marshal(map[string]string{"content": content})
							return domain.RunnerWorkspaceResponse{Status: 200, Payload: payload}, err
						case domain.RunnerWorkspaceOperationReadReviewDraft:
							content, err := runtime.ReadLegacyApprovalDraft(e.sandboxes.Root(), root, req.Path)
							payload, _ := json.Marshal(map[string]string{"content": content})
							return domain.RunnerWorkspaceResponse{Status: 200, Payload: payload}, err
						case domain.RunnerWorkspaceOperationArchiveReviewDrafts:
							err := runtime.ArchiveApprovalDrafts(e.sandboxes.Root(), root, req.Path)
							return domain.RunnerWorkspaceResponse{Status: 200}, err
						case domain.RunnerWorkspaceOperationWrite:
							_, err := runtime.WriteWorkspaceFile(root, req.Path, req.Content, req.ExpectedSHA256)
							return domain.RunnerWorkspaceResponse{Status: 200}, err
						default:
							t.Fatalf("unexpected runner request: %s", req.Operation)
							return domain.RunnerWorkspaceResponse{}, nil
						}
					}
				}
				appendArtifact(&run, "spec", 2, "interface-contract", "interface-contract.md", "text/markdown", []byte("stale attempt"))
				appendArtifact(&run, "spec", 3, "interface-contract", "interface-contract.md", "text/markdown", []byte("original"))
				originalID := run.Artifacts[1].ID
				outer := filepath.Join(root, "interface-contract.md")
				legacyPath := "review-artifacts/old/interface-contract.md"
				if strings.HasPrefix(mode, "legacy") || mode == "leftover" {
					if _, err := runtime.RestoreMissingWorkspaceArtifacts(root, []domain.WorkspaceArtifactFile{approvalRestoreFile(legacyPath, "round two")}); err != nil {
						t.Fatal(err)
					}
				}
				if strings.HasPrefix(mode, "legacy") {
					run.Nodes["review"].ApprovalReview = &domain.ApprovalReview{
						SessionID: "sop-review-old",
						Files:     []domain.ApprovalReviewFile{{ArtifactID: originalID, Path: legacyPath}},
					}
					rootContent := "original"
					if mode == "legacy-conflict" {
						rootContent = "independent outer edit"
					}
					if err := os.WriteFile(outer, []byte(rootContent), 0600); err != nil {
						t.Fatal(err)
					}
					if mode == "legacy-retry" {
						// Simulate a move that finished before the run could commit its binding.
						if err := runtime.ArchiveApprovalDrafts(e.sandboxes.Root(), root, runtime.LegacyApprovalDrafts); err != nil {
							t.Fatal(err)
						}
						run.OwnerInstanceID = "expired-worker"
						run.Generation = 1
						run.LeaseUntil = now.Add(-time.Minute)
					}
				}
				if err := store.PutRun(run); err != nil {
					t.Fatal(err)
				}
				expected := domain.NodeDecisionExpectation{Status: "waiting_approval", Attempt: 3, ReworkCount: 2}
				ctx := context.Background()
				if _, err := e.OpenApprovalReview(ctx, run.ID, "review", domain.NodeDecisionExpectation{Status: expected.Status, Attempt: 2}); err == nil {
					t.Fatal("opened a stale approval card")
				}
				var sessionID string
				switch mode {
				case "interaction", "leftover", "legacy-open", "legacy-retry":
					review, err := e.OpenApprovalReview(ctx, run.ID, "review", expected)
					if err != nil || len(review.Files) != 1 || review.Files[0].ArtifactID != originalID || review.Files[0].Path != "interface-contract.md" {
						t.Fatalf("unexpected review: %#v, %v", review, err)
					}
					sessionID = review.SessionID
					want := "original"
					if strings.HasPrefix(mode, "legacy") {
						want = "round two"
						if sessionID != "sop-review-old" {
							t.Fatal("migration replaced the existing conversation")
						}
					}
					if body, err := os.ReadFile(outer); err != nil || string(body) != want {
						t.Fatalf("workspace contains %q, err %v", body, err)
					}
					if _, err := os.Stat(filepath.Join(root, "review-artifacts")); !os.IsNotExist(err) {
						t.Fatalf("old directory is still in the AI workspace: %v", err)
					}
					if mode == "interaction" || mode == "leftover" {
						for _, content := range []string{"round one", "round two"} {
							if err := os.WriteFile(outer, []byte(content), 0600); err != nil {
								t.Fatal(err)
							}
						}
					}
					again, err := e.OpenApprovalReview(ctx, run.ID, "review", expected)
					if err != nil || again.SessionID != sessionID {
						t.Fatalf("review conversation was replaced: %#v, %v", again, err)
					}
					if mode == "legacy-retry" {
						if state, _ := store.RunState(run.ID); state.OwnerInstanceID != run.OwnerInstanceID || state.Generation != run.Generation {
							t.Fatal("review metadata unexpectedly took over the execution lease")
						}
						if err := store.ReleaseRunLease(run.ID, run.OwnerInstanceID, run.Generation); err != nil {
							t.Fatal(err)
						}
					}
				case "direct":
					if err := e.Approve(run.ID, "review", ""); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("approval accepted a missing output: %v", err)
					}
					if err := os.WriteFile(outer, []byte("round two"), 0600); err != nil {
						t.Fatal(err)
					}
				case "legacy-conflict":
					if err := e.Approve(run.ID, "review", ""); err == nil || !strings.Contains(err.Error(), "不同改动") {
						t.Fatalf("expected conflict, got %v", err)
					}
					waiting, _ := store.RunState(run.ID)
					if waiting.Nodes["review"].Status != "waiting_approval" || len(waiting.Artifacts) != 2 {
						t.Fatal("conflicting changes advanced approval")
					}
					if body, err := os.ReadFile(outer); err != nil || string(body) != "independent outer edit" {
						t.Fatal("conflict overwrote the outer edit")
					}
					if body, err := os.ReadFile(filepath.Join(root, legacyPath)); err != nil || string(body) != "round two" {
						t.Fatal("conflict removed the working draft")
					}
					if err := os.WriteFile(outer, []byte("round two"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				current, _ := store.RunState(run.ID)
				preview, err := e.ApprovalWorkspaceArtifact(ctx, current, "review", originalID)
				previewPath := "interface-contract.md"
				if mode == "legacy-approve" {
					previewPath = legacyPath
				}
				if err != nil || preview.Content != "round two" || preview.Path != previewPath {
					t.Fatalf("preview disagrees with approval content: %#v, %v", preview, err)
				}
				token, err := e.BeginConversationWorkspaceUse(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := e.Approve(run.ID, "review", ""); err == nil {
					t.Fatal("approved while an AI turn held the workspace")
				}
				if err := store.FinishWorkspaceUse(run.ID, token, time.Now().UTC(), nil, ""); err != nil {
					t.Fatal(err)
				}
				if err := e.Approve(run.ID, "review", ""); err != nil {
					t.Fatal(err)
				}
				approved, _ := store.RunState(run.ID)
				if approved.Nodes["review"].Status != "succeeded" || approved.ActiveApprovalReview("review", sessionID) != nil {
					t.Fatal("approval did not close the edit session")
				}
				if archived, _ := store.Artifact(run.ID, originalID); archived.Content != "original" {
					t.Fatal("original archive was overwritten")
				}
				if strings.HasPrefix(mode, "legacy") || mode == "leftover" {
					if _, err := os.Stat(filepath.Join(root, "review-artifacts")); !os.IsNotExist(err) {
						t.Fatalf("old directory is still in the AI workspace: %v", err)
					}
					if body, err := runtime.ReadLegacyApprovalDraft(e.sandboxes.Root(), root, legacyPath); err != nil || body != "round two" {
						t.Fatalf("private history lost the draft: %q %v", body, err)
					}
				}
				if body, err := os.ReadFile(outer); err != nil || string(body) != "round two" {
					t.Fatalf("approved workspace file differs: %q %v", body, err)
				}
				for _, node := range wf.Nodes[2:] {
					_, inputs, _ := runnerArtifactInputs(wf, node, approved)
					found := false
					for _, input := range inputs {
						if strings.HasSuffix(input.Path, "/interface-contract.md") {
							found = input.Content == "round two"
						}
					}
					if !found {
						t.Fatalf("%s did not receive the approved version: %#v", node.ID, inputs)
					}
				}
			})
		}
	}
}

func TestApprovalReviewUsesTheCurrentDocumentAttemptAndOpensTheNearestOutput(t *testing.T) {
	run := domain.Run{
		WorkflowID: domain.LocalSOPDocumentWorkflow,
		WorkflowSnapshot: domain.WorkflowDefinition{
			Nodes: []domain.WorkflowNode{
				{ID: "architecture", ArtifactOutputs: []domain.ArtifactContract{{Name: "design", Path: "design.md"}}},
				{ID: "spec", ArtifactOutputs: []domain.ArtifactContract{{Name: "contract", Path: "interface-contract.md"}}},
				{ID: "review", Type: "approval"},
			},
			Edges: []domain.WorkflowEdge{{Source: "architecture", Target: "spec"}, {Source: "spec", Target: "review"}},
		},
		Nodes: map[string]*domain.NodeRun{
			"architecture": {Attempt: 2, Status: "succeeded"},
			"spec":         {Attempt: 1, Status: "succeeded"},
			"review":       {Attempt: 1, Status: "waiting_approval"},
		},
	}
	appendArtifact(&run, "architecture", 1, "design", "sop-documents/architecture/attempt-1/design.md", "text/markdown", []byte("old design"))
	appendArtifact(&run, "architecture", 2, "design", "sop-documents/architecture/attempt-2/design.md", "text/markdown", []byte("new design"))
	appendArtifact(&run, "spec", 1, "contract", "interface-contract.md", "text/markdown", []byte("new contract"))
	files := approvalWorkspaceFiles(run, "review")
	if len(files) != 2 || files[0].Path != "interface-contract.md" || files[1].Path != "sop-documents/architecture/attempt-2/design.md" || !files[1].declared {
		t.Fatalf("unexpected review files: %+v", files)
	}
}
