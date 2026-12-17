package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/notification"
	"agentflow/internal/runtime"
	"agentflow/internal/tracker"

	"github.com/gin-gonic/gin"
)

func TestBindLocalWorkspaceAndDeliverLocalBranch(t *testing.T) {
	t.Run("native by default", func(t *testing.T) { checkLocalWorkspace(t, "", "/Users/dev/demo-repo") })
	t.Run("selected Docker with source", func(t *testing.T) { checkLocalWorkspace(t, "generic-docker", "/Users/dev/demo-repo") })
	t.Run("selected Docker without source", func(t *testing.T) { checkLocalWorkspace(t, "generic-docker", "") })
}

func checkLocalWorkspace(t *testing.T, sandboxID, source string) {
	t.Setenv("AGENTFLOW_DEPLOYMENT_MODE", "local")
	h, owner := workbenchFixture(t)
	if err := h.repo.PutAssistantSession(owner.ID, domain.AssistantSession{
		ID:               "chat-local",
		ProjectID:        "workbench",
		SandboxProfileID: sandboxID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.PutRunner(domain.Runner{
		ID:            "local-mac",
		Name:          "Local SOP · Mac",
		OwnerUserID:   owner.ID,
		RunnerVersion: domain.RunnerVersionConversationWorkspace,
		Status:        domain.RunnerStatusOnline,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.SetDefaultRunner(owner.ID, "local-mac", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	en := engine.New(h.repo, runtime.NewManager(t.TempDir()))
	h.deps.engine = en
	var hub *runnerControlHub
	var runs *runsHandlers
	_ = newWithNotifications(h.repo, en, tracker.NewService(), "", "", notification.New(h.repo), nil, func(ah *assistantHandlers, rh *runsHandlers) {
		hub = rh.runnerControls
		runs = rh
		h.runnerControls = hub
	})

	var mu sync.Mutex
	var ops []string
	fakeRunnerConnection(t, hub, "local-mac", func(req domain.RunnerWorkspaceRequest) domain.RunnerWorkspaceResponse {
		mu.Lock()
		ops = append(ops, req.Operation)
		mu.Unlock()
		switch req.Operation {
		case domain.RunnerWorkspaceOperationLocalSources:
			if source == "" {
				return domain.RunnerWorkspaceResponse{Status: 400, Error: "empty workspace must not read local directories"}
			}
			raw, _ := json.Marshal(domain.RunnerLocalSources{
				Path:        "/Users/dev/demo-repo",
				Selectable:  true,
				Directories: []string{"/Users/dev/demo-repo/cmd"},
			})
			return domain.RunnerWorkspaceResponse{Payload: raw}
		case domain.RunnerWorkspaceOperationPrepare:
			if source != "" && (req.PreparationInvocation == nil || req.PreparationInvocation.LocalSourcePath != source) {
				return domain.RunnerWorkspaceResponse{Status: 400, Error: "missing localSourcePath on prepare"}
			}
			raw, _ := json.Marshal(runtime.WorkspacePreparationStatus{Status: "ready", Steps: []runtime.WorkspacePreparationStep{}})
			return domain.RunnerWorkspaceResponse{Payload: raw}
		case domain.RunnerWorkspaceOperationInfo:
			return domain.RunnerWorkspaceResponse{Payload: json.RawMessage(`{"available":true,"changes":[]}`)}
		case domain.RunnerWorkspaceOperationDeliverLocalBranch:
			raw, _ := json.Marshal(map[string]string{
				"branch": req.Ref,
				"report": "本地分支：" + req.Ref + "\n- demo-repo：abcdef1234\n",
			})
			return domain.RunnerWorkspaceResponse{Payload: raw}
		default:
			return domain.RunnerWorkspaceResponse{Status: 409, Error: "unexpected op: " + req.Operation}
		}
	})

	c, rec := workbenchContext(owner, http.MethodPost, "/api/assistant/sessions/chat-local/local-workspace",
		bytes.NewBufferString(`{"sourcePath":"`+source+`","projectId":"workbench","runnerId":"local-mac"}`))
	c.Params = gin.Params{{Key: "id", Value: "chat-local"}}
	h.bindLocalWorkspace(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("bindLocalWorkspace status=%d body=%s", rec.Code, rec.Body.String())
	}

	updated, ok := h.repo.AssistantSession(owner.ID, "chat-local")
	if !ok {
		t.Fatal("session missing")
	}
	if updated.WorkspaceRunID == "" || updated.Mode() != domain.AssistantModeWorkspace {
		t.Fatalf("expected workspace mode & bound run, got run=%q mode=%q", updated.WorkspaceRunID, updated.Mode())
	}
	if sandboxID == "" {
		sandboxID = "workbench-native"
	}
	if updated.SandboxProfileID != sandboxID {
		t.Fatalf("expected %q sandbox, got %q", sandboxID, updated.SandboxProfileID)
	}
	runState, ok := h.repo.RunState(updated.WorkspaceRunID)
	if !ok || runState.ExecutionContext.LocalSourcePath != source || runState.WorkflowSnapshot.SandboxProfileID != sandboxID {
		t.Fatalf("unexpected workspace source or sandbox for %s", updated.WorkspaceRunID)
	}

	if source == "" {
		return
	}
	deliverCtx, deliverRec := workbenchContext(owner, http.MethodPost, "/api/runs/"+updated.WorkspaceRunID+"/workspace/deliver-local-branch",
		bytes.NewBufferString(`{"branch":"loopforge/chat-custom"}`))
	deliverCtx.Params = gin.Params{{Key: "id", Value: updated.WorkspaceRunID}}
	runs.deliverWorkspaceLocalBranch(deliverCtx)
	if deliverRec.Code != http.StatusOK {
		t.Fatalf("deliverWorkspaceLocalBranch status=%d body=%s", deliverRec.Code, deliverRec.Body.String())
	}
	if !strings.Contains(deliverRec.Body.String(), "loopforge/chat-custom") {
		t.Fatalf("expected custom branch in delivery response, got %s", deliverRec.Body.String())
	}
}

func TestAssistantMidConversationCLISwitchWithHandoff(t *testing.T) {
	h, _ := workbenchFixture(t)
	user := domain.User{
		LoginName:        "multi-cli-user",
		CodexAPIKey:      "fixture-codex",
		ClaudeCodeAPIKey: "fixture-claude",
	}
	if err := h.repo.PutUser(user); err != nil {
		t.Fatal(err)
	}
	user, _ = h.repo.UserByLoginName(user.LoginName)
	if err := h.repo.PutProject(domain.Project{ID: "multi-proj", Name: "Multi CLI", OwnerID: user.ID}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var prompts []string
	h.generate = func(_ context.Context, prompt string, _ domain.User) (string, error) {
		mu.Lock()
		prompts = append(prompts, prompt)
		turn := len(prompts)
		mu.Unlock()
		if turn == 1 {
			return `{"message":"Codex first draft done.","drafts":[]}`, nil
		}
		return `{"message":"Claude cross-review completed.","drafts":[]}`, nil
	}

	waitDone := func(sessionID string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			g, _ := h.repo.AssistantGeneration(user.ID, sessionID)
			if g.Status != "running" {
				if g.Status != "completed" {
					t.Fatalf("generation failed: %s", g.Error)
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("generation timed out")
	}

	c1, r1 := workbenchContext(user, http.MethodPost, "/api/assistant/generations",
		bytes.NewBufferString(`{"projectId":"multi-proj","sessionId":"handoff-1","executor":"codex","model":"gpt-5.4","messages":[{"role":"user","content":"Implement feature A"}]}`))
	h.startGeneration(c1)
	if r1.Code != http.StatusAccepted {
		t.Fatalf("turn 1 status=%d body=%s", r1.Code, r1.Body.String())
	}
	waitDone("handoff-1")

	s1, _ := h.repo.AssistantSession(user.ID, "handoff-1")
	msgs, _ := json.Marshal(append(s1.Messages, domain.AssistantMessage{Role: "user", Content: "Cross-review the implementation"}))
	c2, r2 := workbenchContext(user, http.MethodPost, "/api/assistant/generations",
		bytes.NewBufferString(`{"projectId":"multi-proj","sessionId":"handoff-1","executor":"claude","model":"claude-sonnet-4-6","messages":`+string(msgs)+`}`))
	h.startGeneration(c2)
	if r2.Code != http.StatusAccepted {
		t.Fatalf("turn 2 mid-conversation CLI switch rejected: status=%d body=%s", r2.Code, r2.Body.String())
	}
	waitDone("handoff-1")

	s2, _ := h.repo.AssistantSession(user.ID, "handoff-1")
	if s2.Executor != "claude-code" || len(s2.Messages) != 4 {
		t.Fatalf("expected executor=claude-code and 4 messages, got executor=%q len=%d", s2.Executor, len(s2.Messages))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 2 || !strings.Contains(prompts[1], "[跨 CLI 接力说明]") {
		t.Fatalf("expected cross-CLI handoff header in turn 2 prompt, got: %v", prompts)
	}
}
