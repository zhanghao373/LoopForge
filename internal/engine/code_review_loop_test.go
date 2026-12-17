package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestCodeReviewSingleNodeArgueMultiBackendFixLoopAndApprove(t *testing.T) {
	e, store := newRecoveryEngine(t)
	e.ConfigureExecution("", "", time.Second, false)

	now := time.Now().UTC()
	wf := domain.WorkflowDefinition{
		ID:               "wf-pr-loop",
		Name:             "PR 交互式评审测试",
		SandboxProfileID: "test-native",
		Nodes: []domain.WorkflowNode{
			{ID: "implement", Name: "代码实现", Type: "agent", AgentID: "developer"},
			{
				ID:              "code-review",
				Name:            "代码评审与修订",
				Type:            "agent",
				AgentID:         "reviewer",
				InteractionMode: domain.NodeInteractionCodeReview,
				FixExecutorID:   "claude-code",
				ArtifactOutputs: []domain.ArtifactContract{
					{Name: "code-review", Path: "code-review.md", MediaType: "text/markdown", Required: true},
				},
			},
			{ID: "delivery", Name: "交付", Type: "approval"},
		},
		Edges: []domain.WorkflowEdge{
			{ID: "e1", Source: "implement", Target: "code-review", When: "success"},
			{ID: "e2", Source: "code-review", Target: "delivery", When: "success"},
		},
	}

	run := domain.Run{
		ID:               "run-pr-loop-1",
		Status:           "running",
		WorkflowID:       wf.ID,
		WorkflowSnapshot: wf,
		CreatedAt:        now,
		Nodes: map[string]*domain.NodeRun{
			"implement":   {NodeID: "implement", Attempt: 1, Status: "succeeded", FinishedAt: now},
			"code-review": {NodeID: "code-review", Attempt: 1, Status: "running", StartedAt: now},
			"delivery":    {NodeID: "delivery", Status: "pending"},
		},
	}

	root := e.RunWorkspace(run.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=dev", "GIT_AUTHOR_EMAIL=dev@example.com",
			"GIT_COMMITTER_NAME=dev", "GIT_COMMITTER_EMAIL=dev@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(root, "handler.go"), []byte("package api\n\nfunc Handle(u *User) string {\n\treturn \"v1\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "handler.go")
	runGit("commit", "-m", "base")

	// Simulate upstream implement node edits (tracked edit + untracked helper).
	if err := os.WriteFile(filepath.Join(root, "handler.go"), []byte("package api\n\nfunc Handle(u *User) string {\n\treturn u.Name\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "helper.go"), []byte("package api\n\nfunc Format(s string) string { return s }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	baseTrees, initTrees := e.initCodeReviewAutoPhase(ctx, run, wf.Nodes[1], 1)
	e.parkCodeReviewInitialOutcome(ctx, run.ID, wf.Nodes[1], 1, run.Generation, domain.ExecutorDefinition{Kind: "codex", Model: "gpt-5.4"}, &domain.GateResult{
		Decision:       "human",
		Reason:         "初审发现 2 处待讨论项",
		ActionRequired: "请确认空指针防御与抽象建议",
		Summary:        "整体结构清晰，存在 1 处空指针隐患与 1 处可选重构建议。",
		Findings: []domain.GateFinding{
			{
				Severity:     "blocker",
				Title:        "u 为 nil 时直接访问 u.Name 会 panic",
				Evidence:     "handler.go 第 4 行未校验 u == nil。",
				Path:         "handler.go",
				StartLine:    4,
				EndLine:      4,
				SuggestedFix: "当 u == nil 时返回空字符串",
			},
			{
				Severity:  "nit",
				Title:     "建议给 Format 增加 Formatter 接口",
				Evidence:  "便于未来注入多种格式化实现。",
				Path:      "helper.go",
				StartLine: 3,
			},
		},
	}, "初审完成", baseTrees, initTrees)

	// Park the Run itself at waiting (as Engine.execute does after node enters waiting_approval).
	parked, _ := store.RunState(run.ID)
	parked.Status = "waiting"
	if err := store.PutRun(parked); err != nil {
		t.Fatal(err)
	}

	overview, err := e.CodeReviewOverview(ctx, run.ID, "code-review")
	if err != nil {
		t.Fatal(err)
	}
	if overview.Counts.Total != 2 || overview.Counts.Open != 2 {
		t.Fatalf("unexpected initial counts: %+v", overview.Counts)
	}

	var nilBugID, nitID string
	for _, th := range overview.Threads {
		if strings.Contains(th.Title, "nil") {
			nilBugID = th.ID
		} else {
			nitID = th.ID
		}
	}

	var mu sync.Mutex
	var invokedBackends []string
	blockFix := make(chan struct{})
	fixStarted := make(chan struct{})
	var fixOnce sync.Once

	e.CodeReviewInvoker = func(invCtx context.Context, _ domain.Run, _ domain.WorkflowNode, ex domain.ExecutorDefinition, _, taskPrompt string, readOnly bool) (string, error) {
		mu.Lock()
		invokedBackends = append(invokedBackends, ex.Kind+":"+ex.Model)
		mu.Unlock()

		if readOnly && strings.Contains(taskPrompt, "Formatter") {
			return "核实了当前仓库仅有单一调用点，无需提前引入接口抽象，撤回该建议。\n```json\n{\"stance\":\"wont_fix\",\"wontFixReason\":\"单调用点无需过度抽象\"}\n```", nil
		}
		if readOnly && strings.Contains(taskPrompt, "本轮增量 Diff") {
			return "```json\n{\"summary\":\"空指针判空及注释均已落实\",\"verified\":[{\"threadId\":\"" + nilBugID + "\",\"passed\":true,\"note\":\"已补充 nil 检查\"}]}\n```", nil
		}
		if !readOnly {
			fixOnce.Do(func() { close(fixStarted) })
			<-blockFix
			if err := os.WriteFile(filepath.Join(root, "handler.go"), []byte("package api\n\nfunc Handle(u *User) string {\n\tif u == nil {\n\t\treturn \"guest\"\n\t}\n\treturn u.Name\n}\n"), 0o644); err != nil {
				return "", err
			}
			return "已在 handler.go 补充 u == nil 返回 guest 的防御逻辑。", nil
		}
		return "同意，按返回 guest 处理更稳妥。\n```json\n{\"stance\":\"confirm_fix\",\"agreedFix\":\"当 u == nil 时返回 guest\"}\n```", nil
	}

	// 1. Argue on nit thread using Codex -> AI concedes -> auto-marked wont_fix!
	tNit, err := e.ArgueCodeReviewThread(ctx, 1, "Alice", run.ID, "code-review", nitID, domain.ArgueCodeReviewThreadRequest{
		Body:  "目前只有一处使用，没必要抽接口吧？",
		Model: "codex:gpt-5.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tNit.Status != domain.CodeReviewThreadWontFix || tNit.WontFixReason != "单调用点无需过度抽象" {
		t.Fatalf("expected nit thread to become wont_fix, got %+v", tNit)
	}

	// 2. Argue on nil bug thread switching Reviewer Backend to Claude Code -> refines agreedFix!
	tNil, err := e.ArgueCodeReviewThread(ctx, 1, "Alice", run.ID, "code-review", nilBugID, domain.ArgueCodeReviewThreadRequest{
		Body:  "u == nil 时应该返回默认值 guest 而不是空串，你看呢？",
		Model: "claude-code:claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatal(err)
	}
	if tNil.AgreedFix != "当 u == nil 时返回 guest" {
		t.Fatalf("expected refined agreedFix, got %q", tNil.AgreedFix)
	}

	// Confirm nil thread for fix.
	if _, err := e.UpdateCodeReviewThread(run.ID, "code-review", nilBugID, domain.UpdateCodeReviewThreadRequest{
		Status: domain.CodeReviewThreadConfirmedFix,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Start Fix Round #1 switching Coder Backend to Cursor!
	round1, err := e.StartCodeReviewRound(1, run.ID, "code-review", domain.StartCodeReviewRoundRequest{
		Model: "cursor:claude-4-sonnet",
	})
	if err != nil {
		t.Fatal(err)
	}
	<-fixStarted

	// Approve while Round #1 is running MUST be blocked.
	if err := e.Approve(run.ID, "code-review", "试图抢跑通过"); err == nil {
		t.Fatal("expected Approve to fail while fix round is running")
	}

	// Release Fix Round #1 and wait for completion.
	close(blockFix)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rd, ok := store.CodeReviewRound(round1.ID)
		if ok && rd.Status == domain.CodeReviewRoundSucceeded {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	settledRound, _ := store.CodeReviewRound(round1.ID)
	if settledRound.Status != domain.CodeReviewRoundSucceeded {
		t.Fatalf("round1 did not succeed: %+v", settledRound)
	}

	// 4. Verify Round #1 Interdiff shows ONLY handler.go (not helper.go which was added before Round #0!).
	interdiff, _, err := e.CodeReviewDiff(ctx, run.ID, "code-review", "round", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(interdiff, "guest") || strings.Contains(interdiff, "helper.go") {
		t.Fatalf("unexpected round1 interdiff:\n%s", interdiff)
	}

	// Full diff vs Base shows BOTH handler.go and untracked helper.go!
	fullDiff, _, err := e.CodeReviewDiff(ctx, run.ID, "code-review", "full", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fullDiff, "handler.go") || !strings.Contains(fullDiff, "helper.go") {
		t.Fatalf("unexpected fullDiff:\n%s", fullDiff)
	}

	// Verify multi-backend invocations happened across codex, claude-code, and cursor!
	mu.Lock()
	backendsJoined := strings.Join(invokedBackends, ",")
	mu.Unlock()
	for _, wantEngine := range []string{"codex:", "claude-code:", "cursor:"} {
		if !strings.Contains(backendsJoined, wantEngine) {
			t.Fatalf("expected multi-backend calls (%s), got %q", wantEngine, backendsJoined)
		}
	}

	// 5. Approve and finish the code-review node -> publishes code-review.md with both fix and wont_fix!
	if err := e.Approve(run.ID, "code-review", "评审与微调全部满意"); err != nil {
		t.Fatal(err)
	}
	afterApprove, _ := store.RunState(run.ID)
	if afterApprove.Nodes["code-review"].Status != "succeeded" {
		t.Fatalf("expected code-review node succeeded, got %+v", afterApprove.Nodes["code-review"])
	}
	var foundReviewDoc string
	for _, art := range afterApprove.Artifacts {
		if art.NodeID == "code-review" && art.Path == "code-review.md" {
			foundReviewDoc = art.Content
			break
		}
	}
	for _, want := range []string{"Round #1", "cursor", "当 u == nil 时返回 guest", "单调用点无需过度抽象", "评审与微调全部满意"} {
		if !strings.Contains(foundReviewDoc, want) {
			t.Fatalf("code-review.md missing %q:\n%s", want, foundReviewDoc)
		}
	}
}

func TestCodeReviewReadOnlyRestoreDetachedArgueAndGreenfieldDiff(t *testing.T) {
	e, store := newRecoveryEngine(t)
	e.ConfigureExecution("", "", time.Second, false)

	now := time.Now().UTC()
	wf := domain.WorkflowDefinition{
		ID:               "wf-greenfield-cr",
		Name:             "无仓库云工作区评审测试",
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
		ID:               "run-greenfield-cr",
		Status:           "waiting",
		WorkflowID:       wf.ID,
		WorkflowSnapshot: wf,
		CreatedAt:        now,
		Nodes: map[string]*domain.NodeRun{
			"code-review": {NodeID: "code-review", Attempt: 1, Status: "waiting_approval", FinishedAt: now},
		},
	}

	root := e.RunWorkspace(run.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	const originalSrc = "package service\n\nfunc Calc(a int) int { return a + 1 }\n"
	if err := os.WriteFile(filepath.Join(root, "service.go"), []byte(originalSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	diff, _, err := e.CodeReviewDiff(ctx, run.ID, "code-review", "full", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "+func Calc(a int) int") {
		t.Fatalf("expected repo-less greenfield workspace diff to include service.go:\n%s", diff)
	}

	th, err := e.CreateCodeReviewThread(ctx, 1, "Bob", run.ID, "code-review", domain.CreateCodeReviewThreadRequest{
		Path:      "service.go",
		StartLine: 3,
		Body:      "需要防止溢出吗？",
	})
	if err != nil {
		t.Fatal(err)
	}

	var verifyEngine string
	e.CodeReviewInvoker = func(_ context.Context, _ domain.Run, _ domain.WorkflowNode, ex domain.ExecutorDefinition, _, taskPrompt string, readOnly bool) (string, error) {
		if readOnly && strings.Contains(taskPrompt, "本轮增量 Diff") {
			verifyEngine = ex.Kind + ":" + ex.Model
			return "```json\n{\"summary\":\"复核通过\",\"verified\":[{\"threadId\":\"" + th.ID + "\",\"passed\":true,\"note\":\"OK\"}]}\n```", nil
		}
		if readOnly {
			// Simulate slow Reviewer (> gateway timeout) AND rogue write attempt in read-only mode!
			_ = os.WriteFile(filepath.Join(root, "service.go"), []byte("ROGUE WRITE"), 0o644)
			_ = os.WriteFile(filepath.Join(root, "rogue.tmp"), []byte("junk"), 0o644)
			time.Sleep(120 * time.Millisecond)
			return "已检查：加上限保护即可。\n```json\n{\"stance\":\"confirm_fix\",\"agreedFix\":\"给 Calc 增加上限校验\"}\n```", nil
		}
		_ = os.WriteFile(filepath.Join(root, "service.go"), []byte("package service\n\nfunc Calc(a int) int { if a > 100 { return 100 }; return a + 1 }\n"), 0o644)
		return "已完成上限校验", nil
	}

	// Simulate TKE CLB / Ingress cutting the HTTP request context at 25ms.
	shortCtx, cancelShort := context.WithTimeout(ctx, 25*time.Millisecond)
	partial, err := e.ArgueCodeReviewThread(shortCtx, 1, "Bob", run.ID, "code-review", th.ID, domain.ArgueCodeReviewThreadRequest{
		Body:  "请帮忙确认修改方案",
		Model: "codex:gpt-5.4",
	})
	cancelShort()
	if err != nil {
		t.Fatal(err)
	}
	if !partial.Arguing {
		t.Fatalf("expected partial response to carry Arguing=true while detached Reviewer finishes, got %+v", partial)
	}

	// Wait for detached Reviewer turn to finish and settle in DB.
	deadline := time.Now().Add(2 * time.Second)
	var settled domain.CodeReviewThread
	for time.Now().Before(deadline) {
		cur, ok := store.CodeReviewThread(th.ID)
		if ok && !cur.Arguing && len(cur.Comments) >= 3 {
			settled = cur
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if settled.Arguing || settled.AgreedFix != "给 Calc 增加上限校验" {
		t.Fatalf("expected detached argue to settle cleanly, got %+v", settled)
	}

	// Verify read-only guard reverted rogue writes!
	gotBytes, err := os.ReadFile(filepath.Join(root, "service.go"))
	if err != nil || string(gotBytes) != originalSrc {
		t.Fatalf("expected service.go to be restored after read-only turn, got %q (err=%v)", string(gotBytes), err)
	}
	if _, err := os.Stat(filepath.Join(root, "rogue.tmp")); !os.IsNotExist(err) {
		t.Fatalf("expected rogue.tmp to be cleaned up, stat err=%v", err)
	}

	// Verify custom ReviewerModel is honored during AutoVerifyFix!
	_, _ = e.UpdateCodeReviewThread(run.ID, "code-review", th.ID, domain.UpdateCodeReviewThreadRequest{
		Status: domain.CodeReviewThreadConfirmedFix,
	})
	autoVerify := true
	round, err := e.StartCodeReviewRound(1, run.ID, "code-review", domain.StartCodeReviewRoundRequest{
		Model:         "codex:gpt-5.4",
		ReviewerModel: "claude-code:claude-opus-4-6",
		AutoVerifyFix: &autoVerify,
	})
	if err != nil {
		t.Fatal(err)
	}
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		rd, ok := store.CodeReviewRound(round.ID)
		if ok && rd.Status == domain.CodeReviewRoundSucceeded {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if verifyEngine != "claude-code:claude-opus-4-6" {
		t.Fatalf("expected AutoVerifyFix to use selected ReviewerModel claude-code:claude-opus-4-6, got %q", verifyEngine)
	}
}

func TestCodeReviewSplitAPIAndWorkerForwardingAndStaleReap(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	apiEngine := New(store, runtime.NewManagerWithLimit(t.TempDir(), 2))
	apiEngine.ConfigureExecution("api-pod-0", "api-pod-0", 30*time.Second, false)

	workerEngine := New(store, runtime.NewManagerWithLimit(t.TempDir(), 2))
	workerEngine.ConfigureExecution("worker-pod-2", "worker-pod-2", 30*time.Second, true)

	const sharedToken = "k8s-shared-control-secret"
	workerMux := http.NewServeMux()
	workerMux.HandleFunc("POST /internal/workspace-checkpoint", workerEngine.HandleWorkspaceCheckpoint)
	workerMux.HandleFunc("POST /internal/runs/{id}/code-review", workerEngine.HandleCodeReviewControl)
	workerSrv := httptest.NewServer(workerMux)
	t.Cleanup(workerSrv.Close)

	apiEngine.ConfigureControl(ControlConfig{Role: "api", Token: sharedToken})
	workerEngine.ConfigureControl(ControlConfig{Role: "worker", URL: workerSrv.URL, Token: sharedToken})
	if err := store.HeartbeatEngineInstance(repo.EngineInstance{
		InstanceID:    "worker-pod-2",
		Role:          "worker",
		ControlURL:    workerSrv.URL,
		WorkspaceHost: "worker-pod-2",
	}, time.Minute); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	wf := domain.WorkflowDefinition{
		ID:               "wf-k8s-cr",
		Name:             "K8s 多实例代码评审测试",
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
	workerRoot := workerEngine.RunWorkspace("run-k8s-cr")
	if err := os.MkdirAll(workerRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerRoot, "server.go"), []byte("package main\nfunc Port() int { return 80 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	run := domain.Run{
		ID:               "run-k8s-cr",
		Status:           "waiting",
		WorkflowID:       wf.ID,
		WorkflowSnapshot: wf,
		WorkspaceHost:    "worker-pod-2",
		WorkspaceRoot:    workerEngine.sandboxes.Root(),
		CreatedAt:        now,
		Nodes: map[string]*domain.NodeRun{
			"code-review": {NodeID: "code-review", Attempt: 1, Status: "waiting_approval", FinishedAt: now},
		},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}
	if err := store.DB.Table("runs").Where("id = ?", run.ID).Updates(map[string]any{
		"workspace_host": run.WorkspaceHost,
		"workspace_root": run.WorkspaceRoot,
	}).Error; err != nil {
		t.Fatal(err)
	}

	workerEngine.CodeReviewInvoker = func(_ context.Context, _ domain.Run, _ domain.WorkflowNode, ex domain.ExecutorDefinition, _, _ string, readOnly bool) (string, error) {
		if readOnly {
			return "Worker 侧核实通过。\n```json\n{\"stance\":\"confirm_fix\",\"agreedFix\":\"将端口从 80 改为 8080\"}\n```", nil
		}
		if err := os.WriteFile(filepath.Join(workerRoot, "server.go"), []byte("package main\nfunc Port() int { return 8080 }\n"), 0o644); err != nil {
			return "", err
		}
		return "已在 Worker 节点完成修改", nil
	}

	ctx := context.Background()
	// 1. API Pod fetches Diff from Worker Pod transparently.
	diff, _, err := apiEngine.CodeReviewDiff(ctx, run.ID, "code-review", "full", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "return 80") {
		t.Fatalf("expected API pod to read diff from Worker pod, got:\n%s", diff)
	}

	// 2. API Pod creates thread + forwards Argue to Worker Pod!
	th, err := apiEngine.CreateCodeReviewThread(ctx, 1, "Alice", run.ID, "code-review", domain.CreateCodeReviewThreadRequest{
		Path:          "server.go",
		StartLine:     2,
		Body:          "默认用非特权端口 8080 吧",
		AskReviewer:   true,
		ReviewerModel: "codex:gpt-5.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if th.AgreedFix != "将端口从 80 改为 8080" {
		t.Fatalf("expected forwarded argue result from worker, got %+v", th)
	}

	// 3. Simulate an orphaned stale round (>60s old with no workspace lease) and verify auto-reap!
	_, _ = apiEngine.UpdateCodeReviewThread(run.ID, "code-review", th.ID, domain.UpdateCodeReviewThreadRequest{
		Status: domain.CodeReviewThreadConfirmedFix,
	})
	session, _ := store.LatestCodeReviewSession(run.ID, "code-review")
	staleRound, _, err := store.BeginCodeReviewRound(session.ID, domain.CodeReviewRound{
		Executor: "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-2 * time.Minute)
	_ = store.DB.Table("code_review_rounds").Where("id = ?", staleRound.ID).Update("started_at", past).Error
	var rawPayload domain.CodeReviewRound
	rawPayload, _ = store.CodeReviewRound(staleRound.ID)
	rawPayload.StartedAt = past
	_ = store.DB.Table("code_review_rounds").Where("id = ?", staleRound.ID).Update("payload", mustMarshalTestJSON(rawPayload)).Error

	// API Pod starts Round #2 -> auto-reaps orphaned Round #1 and forwards Round #2 to Worker Pod!
	autoVerify := false
	round2, err := apiEngine.StartCodeReviewRound(1, run.ID, "code-review", domain.StartCodeReviewRoundRequest{
		Model:         "codex:gpt-5.4",
		AutoVerifyFix: &autoVerify,
	})
	if err != nil {
		t.Fatalf("expected stale round to be reaped and Round #2 to start on worker: %v", err)
	}
	for time.Now().Before(time.Now().Add(3 * time.Second)) {
		rd, ok := store.CodeReviewRound(round2.ID)
		if ok && rd.Status == domain.CodeReviewRoundSucceeded {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	roundDiff, _, err := apiEngine.CodeReviewDiff(ctx, run.ID, "code-review", "round", round2.Number, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(roundDiff, "+func Port() int { return 8080 }") {
		t.Fatalf("expected Round #2 interdiff from Worker pod, got:\n%s", roundDiff)
	}
}

func mustMarshalTestJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestCodeReviewCrossReviewWithAntigravityInPersonalMode(t *testing.T) {
	t.Setenv("AGENTFLOW_DEPLOYMENT_MODE", "local")
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	eng := New(store, runtime.NewManagerWithLimit(t.TempDir(), 2))
	eng.ConfigureExecution("local-inst", "local-inst", 30*time.Second, true)

	// Antigravity (agy) must resolve cleanly as a personal executor in local mode!
	ex, err := eng.ResolveCodeReviewExecutor("agy:gemini-3.8-flash-medium", "", "high", "codex")
	if err != nil {
		t.Fatalf("ResolveCodeReviewExecutor rejected agy in personal mode: %v", err)
	}
	if ex.Kind != "agy" || ex.Model != "gemini-3.8-flash-medium" || ex.Effort != "high" {
		t.Fatalf("unexpected resolved agy executor: %+v", ex)
	}

	now := time.Now().UTC()
	wf := domain.WorkflowDefinition{
		ID:               "wf-cross-agy",
		Name:             "异构 CLI 交叉审核测试",
		SandboxProfileID: "test-native",
		Nodes: []domain.WorkflowNode{
			{ID: "impl", Name: "开发", Type: "agent", AgentID: "coder"},
			{ID: "code-review", Name: "代码评审", Type: "agent", AgentID: "reviewer", InteractionMode: domain.NodeInteractionCodeReview},
		},
		Edges: []domain.WorkflowEdge{{Source: "impl", Target: "code-review"}},
	}
	ws := eng.RunWorkspace("run-cross-agy")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	origCode := "package main\nfunc Divide(a, b int) int { return a / b }\n"
	if err := os.WriteFile(filepath.Join(ws, "math.go"), []byte(origCode), 0o644); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{
		ID:               "run-cross-agy",
		Status:           "waiting",
		WorkflowID:       wf.ID,
		WorkflowSnapshot: wf,
		WorkspaceHost:    "local-inst",
		WorkspaceRoot:    eng.sandboxes.Root(),
		CreatedAt:        now,
		Nodes: map[string]*domain.NodeRun{
			"code-review": {NodeID: "code-review", Attempt: 1, Status: "waiting_approval", FinishedAt: now},
		},
	}
	if err := store.PutRun(run); err != nil {
		t.Fatal(err)
	}

	eng.CodeReviewInvoker = func(_ context.Context, _ domain.Run, _ domain.WorkflowNode, invoked domain.ExecutorDefinition, _, _ string, readOnly bool) (string, error) {
		if !readOnly {
			t.Fatal("cross-review must run in readOnly mode")
		}
		if invoked.Kind != "agy" {
			t.Fatalf("expected agy cross-reviewer, got %q", invoked.Kind)
		}
		// Simulate accidental file mutation during cross-review; tree snapshot must revert it!
		_ = os.WriteFile(filepath.Join(ws, "math.go"), []byte("package main\n// mutated by rogue reviewer\n"), 0o644)
		return "Antigravity 交叉审查完成。\n```json\n{\"summary\":\"发现除零风险\",\"findings\":[{\"path\":\"math.go\",\"startLine\":2,\"endLine\":2,\"severity\":\"blocker\",\"title\":\"b 为 0 时触发 panic\",\"evidence\":\"缺少 b == 0 保护\",\"suggestedFix\":\"当 b == 0 时返回错误或 0\"}]}\n```", nil
	}

	sess, err := eng.RunCrossReviewPass(context.Background(), 1, run.ID, "code-review", domain.CrossReviewCodeReviewRequest{
		Model:  "agy:gemini-3.8-flash-medium",
		Effort: "high",
		Focus:  "算术边界与 panic 风险",
	})
	if err != nil {
		t.Fatalf("RunCrossReviewPass failed: %v", err)
	}
	if len(sess.Passes) != 1 || sess.Passes[0].Engine != "agy" || sess.Passes[0].Findings != 1 {
		t.Fatalf("unexpected cross-review passes: %+v", sess.Passes)
	}
	gotCode, _ := os.ReadFile(filepath.Join(ws, "math.go"))
	if string(gotCode) != origCode {
		t.Fatalf("read-only cross-review did not revert accidental mutation: %q", string(gotCode))
	}
	ov, err := eng.CodeReviewOverview(context.Background(), run.ID, "code-review")
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Threads) != 1 || ov.Threads[0].Origin != "cross_review" || ov.Threads[0].Comments[0].Engine != "agy" {
		t.Fatalf("expected cross_review thread tagged with agy, got %+v", ov.Threads)
	}
}
