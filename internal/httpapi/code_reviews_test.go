package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestCodeReviewHTTPMultiBackendFlow(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	mgr := runtime.NewManagerWithLimit(t.TempDir(), 2)
	eng := engine.New(store, mgr)
	eng.ConfigureExecution("", "", time.Second, false)

	router := New(store, eng, nil, "", "")

	now := time.Now().UTC()
	wf := domain.WorkflowDefinition{
		ID:               "wf-http-cr",
		Name:             "HTTP PR 评审",
		SandboxProfileID: "test-native",
		Nodes: []domain.WorkflowNode{
			{
				ID:              "code-review",
				Name:            "代码评审与修订",
				Type:            "agent",
				AgentID:         "reviewer",
				InteractionMode: domain.NodeInteractionCodeReview,
			},
		},
	}
	run := domain.Run{
		ID:               "run-http-cr",
		Status:           "waiting",
		WorkflowID:       wf.ID,
		WorkflowSnapshot: wf,
		CreatedAt:        now,
		Nodes: map[string]*domain.NodeRun{
			"code-review": {NodeID: "code-review", Attempt: 1, Status: "waiting_approval", FinishedAt: now},
		},
	}
	root := eng.RunWorkspace(run.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCmd := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("git %v: %v (%s)", args, runErr, string(out))
		}
	}
	gitCmd("init")
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nvar X = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd("add", "main.go")
	gitCmd("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nvar X = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}

	eng.CodeReviewInvoker = func(_ context.Context, _ domain.Run, _ domain.WorkflowNode, ex domain.ExecutorDefinition, _, _ string, readOnly bool) (string, error) {
		if readOnly {
			return "来自 " + ex.Kind + " 的审查确认：建议改为常量。\n```json\n{\"stance\":\"confirm_fix\",\"agreedFix\":\"将 var X = 2 改为 const X = 2\"}\n```", nil
		}
		if writeErr := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\nconst X = 2\n"), 0o644); writeErr != nil {
			return "", writeErr
		}
		return "已按要求修改为 const X = 2", nil
	}

	call := func(method, url string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, url, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. Create line comment asking Claude Reviewer.
	resp := call(http.MethodPost, "/api/runs/run-http-cr/nodes/code-review/code-review/threads", domain.CreateCodeReviewThreadRequest{
		Path:          "main.go",
		StartLine:     2,
		Body:          "这里是不是用 const 更好？",
		AskReviewer:   true,
		ReviewerModel: "claude-code:claude-sonnet-4-6",
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("create thread failed: %d %s", resp.Code, resp.Body.String())
	}
	var created domain.CodeReviewThread
	_ = json.Unmarshal(resp.Body.Bytes(), &created)
	if len(created.Comments) != 2 || created.AgreedFix != "将 var X = 2 改为 const X = 2" {
		t.Fatalf("unexpected created thread: %+v", created)
	}

	// 2. Confirm thread for fix via PATCH.
	resp = call(http.MethodPatch, "/api/runs/run-http-cr/nodes/code-review/code-review/threads/"+created.ID, domain.UpdateCodeReviewThreadRequest{
		Status: domain.CodeReviewThreadConfirmedFix,
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("patch thread failed: %d %s", resp.Code, resp.Body.String())
	}

	// 3. Start Fix Round #1 using Codex Backend!
	autoVerify := false
	resp = call(http.MethodPost, "/api/runs/run-http-cr/nodes/code-review/code-review/rounds", domain.StartCodeReviewRoundRequest{
		Model:         "codex:gpt-5.4",
		AutoVerifyFix: &autoVerify,
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("start round failed: %d %s", resp.Code, resp.Body.String())
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ov := call(http.MethodGet, "/api/runs/run-http-cr/nodes/code-review/code-review", nil)
		var state domain.CodeReviewOverview
		_ = json.Unmarshal(ov.Body.Bytes(), &state)
		if len(state.Rounds) == 1 && state.Rounds[0].Status == domain.CodeReviewRoundSucceeded {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	diffResp := call(http.MethodGet, "/api/runs/run-http-cr/nodes/code-review/code-review/diff?mode=round&round=1", nil)
	if diffResp.Code != http.StatusOK || !bytes.Contains(diffResp.Body.Bytes(), []byte("+const X = 2")) {
		t.Fatalf("unexpected round diff: %d %s", diffResp.Code, diffResp.Body.String())
	}
}
