package httpapi

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/runtime"

	"github.com/gin-gonic/gin"
)

func TestCodexSandboxWorkspace(t *testing.T) {
	t.Setenv("AGENTFLOW_DEPLOYMENT_MODE", "local")
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "true")
	h, u := workbenchFixture(t)
	h.engine = engine.New(h.repo, runtime.NewManager(t.TempDir()))
	root := t.TempDir()
	t.Setenv("AGENTFLOW_CODEX_AUTH_DIR", root)
	dir := filepath.Join(root, strconv.FormatInt(u.ID, 10))
	if os.Mkdir(dir, 0700) != nil || os.WriteFile(filepath.Join(dir, "auth.json"), []byte("private"), 0600) != nil {
		t.Fatal("fixture")
	}
	c, w := workbenchContext(u, "POST", "/api/assistant/sessions/chat/codex-workspace", bytes.NewBufferString("{}"))
	public := h.publicUsers(c, []domain.User{u, {ID: u.ID + 1, CodexSandboxConfigured: true}})
	if !public[0].CodexSandboxConfigured || public[1].CodexSandboxConfigured {
		t.Fatal("wrong account status")
	}
	if err := h.repo.PutAssistantSession(u.ID, domain.AssistantSession{ID: "chat", ProjectID: "workbench", SandboxProfileID: "generic-docker", ExecutionTarget: &domain.AssistantExecutionTarget{Pool: domain.ExecutionModeCloud}}); err != nil {
		t.Fatal(err)
	}
	c.Params = gin.Params{{Key: "id", Value: "chat"}}
	h.bindCodexWorkspace(c)
	if w.Code != 200 {
		t.Fatalf("failed %d %s", w.Code, w.Body.String())
	}
	saved, _ := h.repo.AssistantSession(u.ID, "chat")
	run, found := h.repo.RunState(saved.WorkspaceRunID)
	if !found || saved.Mode() != domain.AssistantModeWorkspace || run.ExecutionContext.ExecutionRunnerID != "" || run.WorkflowSnapshot.SandboxProfileID != "generic-docker" || run.ExecutionContext.ExecutionMode != domain.ExecutionModeCloud {
		t.Fatal("not bound to platform Docker")
	}
	if !assistantLoginForModel(u, "codex:default", saved.ExecutionTarget, false) || assistantLoginForModel(u, "codex:default", &domain.AssistantExecutionTarget{Pool: domain.ExecutionModeRunner, RunnerID: "mac"}, false) {
		t.Fatal("wrong login scope")
	}
	launch := &runsHandlers{deps: h.deps}
	status := launch.cloudLaunchStatus("workbench", u, run.WorkflowSnapshot, []engine.SOPLaunchCLI{{Provider: "codex"}})
	if status.Auth["codex"] != "sandbox_login" || status.ID != "" {
		t.Fatal("codex-only SOP should use sandbox")
	}
	login := &codexLoginHandlers{deps: h.deps}
	for _, test := range []struct {
		method, origin string
		want           int
		status         string
	}{
		{"DELETE", "https://elsewhere.example", 403, ""},
		{"GET", "", 200, "connected"},
		{"DELETE", "http://example.com", 200, "signed_out"},
		{"GET", "", 200, "signed_out"},
	} {
		c, w := workbenchContext(u, test.method, "/api/auth/codex-sandbox", bytes.NewBuffer(nil))
		c.Request.Header.Set("Origin", test.origin)
		login.account(c)
		if w.Code != test.want || !bytes.Contains(w.Body.Bytes(), []byte(test.status)) || bytes.Contains(w.Body.Bytes(), []byte("private")) {
			t.Fatalf("status %d %s", w.Code, w.Body.String())
		}
	}
}
