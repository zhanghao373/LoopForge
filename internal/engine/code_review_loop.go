package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

const codeReviewDiffLimit = 1024 * 1024

type localGitSnapshotTarget struct {
	key   string
	label string
	path  string
}

func localGitTargetsForRun(root string, run domain.Run) []localGitSnapshotTarget {
	repos := run.RepositoryContexts()
	if len(repos) == 0 {
		if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
			return []localGitSnapshotTarget{{key: "workspace", label: "", path: root}}
		}
		return nil
	}
	var targets []localGitSnapshotTarget
	seen := map[string]bool{}
	for _, rc := range repos {
		dir := filepath.Clean(filepath.FromSlash(rc.WorkspaceDir))
		if dir == "." {
			dir = ""
		}
		if dir == ".." || strings.HasPrefix(dir, ".."+string(filepath.Separator)) {
			continue
		}
		full := filepath.Join(root, dir)
		if _, err := os.Stat(filepath.Join(full, ".git")); err != nil {
			continue
		}
		label := filepath.ToSlash(dir)
		key := label
		if key == "" || key == "." {
			key = "workspace"
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, localGitSnapshotTarget{key: key, label: label, path: full})
	}
	if len(targets) == 0 {
		if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
			targets = append(targets, localGitSnapshotTarget{key: "workspace", label: "", path: root})
		}
	}
	return targets
}

func snapshotLocalRunTrees(ctx context.Context, root string, run domain.Run) (map[string]string, map[string]string, error) {
	if len(run.RepositoryContexts()) == 0 {
		_ = gitwork.EnsureWorkspaceGitBaseline(ctx, root)
	}
	targets := localGitTargetsForRun(root, run)
	baseTrees := make(map[string]string, len(targets))
	headTrees := make(map[string]string, len(targets))
	for _, target := range targets {
		if base, err := gitwork.ResolveBaseTree(ctx, target.path, ""); err == nil && base != "" {
			baseTrees[target.key] = base
		}
		head, err := gitwork.SnapshotWorktreeTree(ctx, target.path)
		if err != nil {
			return nil, nil, err
		}
		headTrees[target.key] = head
	}
	return baseTrees, headTrees, nil
}

func restoreLocalRunTrees(ctx context.Context, root string, run domain.Run, targetTrees map[string]string) error {
	if len(targetTrees) == 0 {
		return nil
	}
	for _, target := range localGitTargetsForRun(root, run) {
		want := strings.TrimSpace(targetTrees[target.key])
		if want == "" {
			continue
		}
		if err := gitwork.RestoreWorktreeTree(ctx, target.path, want); err != nil {
			return err
		}
	}
	return nil
}

func diffLocalRunTrees(ctx context.Context, root string, run domain.Run, beforeTrees, afterTrees map[string]string, rawPath string) (string, bool, error) {
	rawPath = strings.Trim(filepath.ToSlash(strings.TrimSpace(rawPath)), "/")
	if rawPath == "." {
		rawPath = ""
	}
	if strings.Contains(rawPath, "..") {
		return "", false, fmt.Errorf("invalid workspace path")
	}
	targets := localGitTargetsForRun(root, run)
	var combined strings.Builder
	for _, target := range targets {
		before := strings.TrimSpace(beforeTrees[target.key])
		if before == "" {
			resolved, err := gitwork.ResolveBaseTree(ctx, target.path, "")
			if err != nil {
				continue
			}
			before = resolved
		}
		after := strings.TrimSpace(afterTrees[target.key])
		if after == "" {
			live, err := gitwork.SnapshotWorktreeTree(ctx, target.path)
			if err != nil {
				return "", false, err
			}
			after = live
		}
		if before == after {
			continue
		}
		rel := rawPath
		if target.label != "" {
			prefix := strings.TrimSuffix(target.label, "/") + "/"
			if rawPath != "" && !strings.HasPrefix(rawPath, prefix) {
				continue
			}
			rel = strings.TrimPrefix(rawPath, prefix)
		}
		diff, truncated, err := gitwork.DiffTreeObjects(ctx, target.path, before, after, target.label, rel, codeReviewDiffLimit)
		if err != nil {
			return "", false, err
		}
		combined.WriteString(diff)
		if combined.Len() > codeReviewDiffLimit {
			return combined.String()[:codeReviewDiffLimit], true, nil
		}
		if truncated {
			return combined.String(), true, nil
		}
	}
	return combined.String(), false, nil
}

func localWorkspaceTreeOperation(ctx context.Context, root string, run domain.Run, request domain.RunnerWorkspaceRequest) domain.RunnerWorkspaceResponse {
	switch request.Operation {
	case domain.RunnerWorkspaceOperationSnapshotTrees:
		baseTrees, headTrees, err := snapshotLocalRunTrees(ctx, root, run)
		if err != nil {
			return domain.RunnerWorkspaceResponse{Status: http.StatusBadRequest, Error: err.Error()}
		}
		raw, _ := json.Marshal(map[string]any{"baseTrees": baseTrees, "trees": headTrees})
		return domain.RunnerWorkspaceResponse{Status: http.StatusOK, Payload: raw}
	case domain.RunnerWorkspaceOperationTreeDiff:
		diff, truncated, err := diffLocalRunTrees(ctx, root, run, request.BeforeTrees, request.AfterTrees, request.Path)
		if err != nil {
			return domain.RunnerWorkspaceResponse{Status: http.StatusBadRequest, Error: err.Error()}
		}
		raw, _ := json.Marshal(map[string]any{"diff": diff, "truncated": truncated})
		return domain.RunnerWorkspaceResponse{Status: http.StatusOK, Payload: raw}
	case domain.RunnerWorkspaceOperationRestoreTrees:
		if err := restoreLocalRunTrees(ctx, root, run, request.BeforeTrees); err != nil {
			return domain.RunnerWorkspaceResponse{Status: http.StatusBadRequest, Error: err.Error()}
		}
		return domain.RunnerWorkspaceResponse{Status: http.StatusOK, Payload: json.RawMessage(`{"ok":true}`)}
	default:
		return domain.RunnerWorkspaceResponse{Status: http.StatusBadRequest, Error: "unsupported workspace operation"}
	}
}

func buildWorkspaceTreeRequest(run domain.Run, operation string) domain.RunnerWorkspaceRequest {
	execCtx := run.ExecutionContext
	req := domain.RunnerWorkspaceRequest{
		RunID:           WorkspaceRunID(run),
		RunStatus:       run.Status,
		RunKind:         run.Kind,
		WorkspaceLayout: execCtx.RunnerWorkspaceLayout,
		Operation:       operation,
		Repositories:    run.RepositoryContexts(),
	}
	if execCtx.LocalSourcesIsolated || execCtx.LocalSourcePath != "" || len(execCtx.LocalSourcePaths) > 0 {
		req.LocalSourceDirectories = (domain.RunnerInvocation{
			LocalSourcePath:     execCtx.LocalSourcePath,
			LocalSourcePaths:    execCtx.LocalSourcePaths,
			LocalBranchDelivery: execCtx.LocalBranchDelivery,
		}).SourceDirectories()
	}
	return req
}

func (e *Engine) SnapshotRunWorkspaceTrees(ctx context.Context, run domain.Run) (map[string]string, map[string]string, error) {
	if e.defaultExecutionRunner(run) == "" && !e.foreignWorkspaceBind(run) {
		root, reason := e.LocalRunWorkspace(run)
		if reason != "" {
			return nil, nil, fmt.Errorf("%s", reason)
		}
		return snapshotLocalRunTrees(ctx, root, run)
	}
	resp, err := e.requestWorkspaceCheckpoint(ctx, run, buildWorkspaceTreeRequest(run, domain.RunnerWorkspaceOperationSnapshotTrees))
	if err != nil {
		return nil, nil, err
	}
	if resp.Error != "" {
		return nil, nil, fmt.Errorf("%s", resp.Error)
	}
	var payload struct {
		BaseTrees map[string]string `json:"baseTrees"`
		Trees     map[string]string `json:"trees"`
	}
	if err := json.Unmarshal(resp.Payload, &payload); err != nil {
		return nil, nil, err
	}
	return payload.BaseTrees, payload.Trees, nil
}

func (e *Engine) DiffRunWorkspaceTrees(ctx context.Context, run domain.Run, beforeTrees, afterTrees map[string]string, path string) (string, bool, error) {
	if e.defaultExecutionRunner(run) == "" && !e.foreignWorkspaceBind(run) {
		root, reason := e.LocalRunWorkspace(run)
		if reason != "" {
			return "", false, fmt.Errorf("%s", reason)
		}
		return diffLocalRunTrees(ctx, root, run, beforeTrees, afterTrees, path)
	}
	req := buildWorkspaceTreeRequest(run, domain.RunnerWorkspaceOperationTreeDiff)
	req.BeforeTrees = beforeTrees
	req.AfterTrees = afterTrees
	req.Path = path
	resp, err := e.requestWorkspaceCheckpoint(ctx, run, req)
	if err != nil {
		return "", false, err
	}
	if resp.Error != "" {
		return "", false, fmt.Errorf("%s", resp.Error)
	}
	var payload struct {
		Diff      string `json:"diff"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(resp.Payload, &payload); err != nil {
		return "", false, err
	}
	return payload.Diff, payload.Truncated, nil
}

func (e *Engine) RestoreRunWorkspaceTrees(ctx context.Context, run domain.Run, targetTrees map[string]string) error {
	if len(targetTrees) == 0 {
		return nil
	}
	if e.defaultExecutionRunner(run) == "" && !e.foreignWorkspaceBind(run) {
		root, reason := e.LocalRunWorkspace(run)
		if reason != "" {
			return fmt.Errorf("%s", reason)
		}
		return restoreLocalRunTrees(ctx, root, run, targetTrees)
	}
	req := buildWorkspaceTreeRequest(run, domain.RunnerWorkspaceOperationRestoreTrees)
	req.BeforeTrees = targetTrees
	resp, err := e.requestWorkspaceCheckpoint(ctx, run, req)
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return fmt.Errorf("%s", resp.Error)
	}
	return nil
}

func (e *Engine) initCodeReviewAutoPhase(ctx context.Context, run domain.Run, node domain.WorkflowNode, attempt int) (map[string]string, map[string]string) {
	baseTrees, initialTrees, _ := e.SnapshotRunWorkspaceTrees(ctx, run)
	_, _ = e.repo.PutCodeReviewSession(domain.CodeReviewSession{
		ID:            repo.CodeReviewSessionID(run.ID, node.ID, attempt),
		RunID:         run.ID,
		NodeID:        node.ID,
		Attempt:       attempt,
		Phase:         domain.CodeReviewPhaseAutoReviewing,
		AutoVerifyFix: true,
		BaseTrees:     baseTrees,
		InitialTrees:  initialTrees,
	})
	return baseTrees, initialTrees
}

func normalizeReviewSeverity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "blocker", "critical", "p0", "high":
		return "blocker"
	case "major", "medium", "p1", "warn", "warning":
		return "major"
	case "question", "discuss":
		return "question"
	case "nit", "minor", "low", "p2", "style":
		return "nit"
	default:
		return "major"
	}
}

func (e *Engine) parkCodeReviewInitialOutcome(
	ctx context.Context,
	runID string,
	node domain.WorkflowNode,
	attempt, generation int,
	ex domain.ExecutorDefinition,
	gate *domain.GateResult,
	output string,
	baseTrees, initialTrees map[string]string,
) {
	if current, ok := e.repo.RunState(runID); ok {
		if len(initialTrees) > 0 {
			// Guard against any accidental shell edits during the read-only pre-review.
			_ = e.RestoreRunWorkspaceTrees(ctx, current, initialTrees)
		}
		if len(baseTrees) == 0 || len(initialTrees) == 0 {
			if b, h, err := e.SnapshotRunWorkspaceTrees(ctx, current); err == nil {
				if len(baseTrees) == 0 {
					baseTrees = b
				}
				if len(initialTrees) == 0 {
					initialTrees = h
				}
			}
		}
	}
	summary := ""
	var findings []domain.GateFinding
	if gate != nil {
		summary = strings.TrimSpace(gate.Summary)
		if summary == "" {
			summary = strings.TrimSpace(gate.Reason)
		}
		findings = gate.Findings
	}
	if summary == "" {
		summary = strings.TrimSpace(output)
		if len(summary) > 1200 {
			summary = summary[:1200] + "…"
		}
	}

	sessionID := repo.CodeReviewSessionID(runID, node.ID, attempt)
	session, err := e.repo.PutCodeReviewSession(domain.CodeReviewSession{
		ID:            sessionID,
		RunID:         runID,
		NodeID:        node.ID,
		Attempt:       attempt,
		Phase:         domain.CodeReviewPhaseDeliberating,
		AutoVerifyFix: true,
		BaseTrees:     baseTrees,
		InitialTrees:  initialTrees,
		Summary:       summary,
		Passes: []domain.CodeReviewPassSummary{{
			Engine:    ex.Kind,
			Model:     ex.Model,
			Effort:    ex.Effort,
			Origin:    "initial",
			Findings:  len(findings),
			Summary:   summary,
			CreatedAt: time.Now().UTC(),
		}},
	})
	if err == nil {
		for _, f := range findings {
			body := strings.TrimSpace(f.Evidence)
			if body == "" {
				body = f.Title
			}
			suggestedFix := strings.TrimSpace(f.SuggestedFix)
			if suggestedFix != "" {
				body += "\n\n**建议修改方案**：" + suggestedFix
			}
			suggestAction := domain.CodeReviewSuggestNone
			if suggestedFix != "" || normalizeReviewSeverity(f.Severity) == "blocker" || normalizeReviewSeverity(f.Severity) == "major" {
				suggestAction = domain.CodeReviewSuggestConfirmFix
			}
			_, _ = e.repo.CreateCodeReviewThread(domain.CodeReviewThread{
				SessionID:  session.ID,
				RunID:      runID,
				NodeID:     node.ID,
				Repository: strings.TrimSpace(f.Repository),
				Path:       strings.Trim(filepath.ToSlash(strings.TrimSpace(f.Path)), "/"),
				Side:       "RIGHT",
				StartLine:  f.StartLine,
				EndLine:    max(f.StartLine, f.EndLine),
				Severity:   normalizeReviewSeverity(f.Severity),
				Origin:     "ai_review",
				Status:     domain.CodeReviewThreadOpen,
				Title:      f.Title,
				AgreedFix:  suggestedFix,
			}, domain.CodeReviewComment{
				AuthorKind:      domain.CodeReviewAuthorAIReviewer,
				AuthorName:      ex.Kind + " Reviewer",
				Engine:          ex.Kind,
				Model:           ex.Model,
				Body:            body,
				SuggestedAction: suggestAction,
				SuggestedFix:    suggestedFix,
			})
		}
	}

	activity := "等待代码评审与修订"
	if len(findings) > 0 {
		activity = fmt.Sprintf("等待代码评审与修订（AI 初审提出 %d 条意见）", len(findings))
	} else {
		activity = "等待代码评审与修订（AI 初审未发现阻断项）"
	}

	e.updateRun(runID, func(r *domain.Run) {
		nr := r.Nodes[node.ID]
		if !shouldCommitNodeOutcome(*r, nr, generation, attempt, true) {
			return
		}
		nr.Output = output
		nr.Error = ""
		nr.Status = "waiting_approval"
		nr.Activity = activity
		nr.FinishedAt = time.Now().UTC()
		e.event(r, node.ID, "gate.waiting", activity)
	})
}

func (e *Engine) defaultCodeReviewExecutors(run domain.Run, nodeID string) (reviewer, coder string) {
	wf := workflowForRun(e.repo, run)
	var target domain.WorkflowNode
	for _, n := range wf.Nodes {
		if n.ID == nodeID {
			target = n
			break
		}
	}
	if agent, ok := workflowAgent(e.repo, wf, target.AgentID); ok {
		if ex, err := resolveNodeExecutor(e.repo, target, agent); err == nil {
			reviewer = ex.Kind
		}
	}
	if reviewer == "" {
		reviewer = "codex"
	}
	if fix := strings.TrimSpace(target.FixExecutorID); fix != "" {
		coder = normalizeExecutorKind(fix)
	}
	if coder == "" {
		for _, edge := range wf.Edges {
			if edge.Target != nodeID {
				continue
			}
			for _, pred := range wf.Nodes {
				if pred.ID == edge.Source && pred.Type == "agent" {
					if agent, ok := workflowAgent(e.repo, wf, pred.AgentID); ok {
						if ex, err := resolveNodeExecutor(e.repo, pred, agent); err == nil && ex.Kind != "" {
							coder = ex.Kind
							break
						}
					}
				}
			}
			if coder != "" {
				break
			}
		}
	}
	if coder == "" {
		coder = reviewer
	}
	return reviewer, coder
}

func normalizeExecutorKind(raw string) string {
	id := strings.ToLower(strings.TrimSpace(raw))
	if id == "claude" {
		return "claude-code"
	}
	return id
}

// ResolveCodeReviewExecutor parses either "<engine>:<model>" or separate
// executor + model + effort inputs, without locking the review node to one CLI.
func (e *Engine) ResolveCodeReviewExecutor(rawModel, rawExecutor, effort, fallbackExecutor string) (domain.ExecutorDefinition, error) {
	engineID := normalizeExecutorKind(rawExecutor)
	modelID := strings.TrimSpace(rawModel)
	if before, after, hasPrefix := strings.Cut(modelID, ":"); hasPrefix && strings.TrimSpace(before) != "" {
		candidate := normalizeExecutorKind(before)
		if candidate == "mock" || candidate == "codebuddy" || candidate == "codex" || candidate == "claude-code" || slices.Contains(domain.AgentCLIExecutorKinds, candidate) {
			engineID = candidate
			modelID = strings.TrimSpace(after)
		}
	}
	if engineID == "" {
		engineID = normalizeExecutorKind(fallbackExecutor)
	}
	if engineID == "" {
		engineID = "codex"
	}
	var ex domain.ExecutorDefinition
	var found bool
	if engineID == "mock" {
		ex, found = e.repo.Executor("mock")
	} else {
		ex, found = repo.SOPExecutor(engineID)
		if !found {
			ex, found = repo.BuiltInExecutorForKind(engineID)
		}
	}
	if !found {
		return domain.ExecutorDefinition{}, fmt.Errorf("不支持的执行器 %q", engineID)
	}
	if runtime.PersonalExecutorsOnly() && ex.Kind != "mock" && !runtime.IsPersonalExecutor(ex.Kind) {
		return domain.ExecutorDefinition{}, fmt.Errorf("当前模式仅支持选择 Codex、Cursor、Antigravity 或 Claude Code")
	}
	if modelID != "" && modelID != "default" {
		ex.Model = modelID
	}
	if trimmedEffort := strings.TrimSpace(effort); trimmedEffort != "" {
		ex.Effort = trimmedEffort
	}
	return ex, nil
}

func (e *Engine) ensureCodeReviewSession(ctx context.Context, run domain.Run, nodeID string) (domain.CodeReviewSession, error) {
	if session, ok := e.repo.LatestCodeReviewSession(run.ID, nodeID); ok {
		return session, nil
	}
	nr := run.Nodes[nodeID]
	if nr == nil {
		return domain.CodeReviewSession{}, fmt.Errorf("节点 %s 不存在", nodeID)
	}
	baseTrees, initialTrees, _ := e.SnapshotRunWorkspaceTrees(ctx, run)
	return e.repo.PutCodeReviewSession(domain.CodeReviewSession{
		ID:            repo.CodeReviewSessionID(run.ID, nodeID, max(1, nr.Attempt)),
		RunID:         run.ID,
		NodeID:        nodeID,
		Attempt:       max(1, nr.Attempt),
		Phase:         domain.CodeReviewPhaseDeliberating,
		AutoVerifyFix: true,
		BaseTrees:     baseTrees,
		InitialTrees:  initialTrees,
	})
}

type codeReviewNoForwardKey struct{}

type internalCodeReviewControlRequest struct {
	Action      string                               `json:"action"` // argue, start_round, cancel_round, cross_review
	ActorUserID int64                                `json:"actorUserId,omitempty"`
	ActorName   string                               `json:"actorName,omitempty"`
	NodeID      string                               `json:"nodeId"`
	ThreadID    string                               `json:"threadId,omitempty"`
	RoundID     string                               `json:"roundId,omitempty"`
	Argue       *domain.ArgueCodeReviewThreadRequest `json:"argue,omitempty"`
	StartRound  *domain.StartCodeReviewRoundRequest  `json:"startRound,omitempty"`
	CrossReview *domain.CrossReviewCodeReviewRequest `json:"crossReview,omitempty"`
}

func (e *Engine) shouldForwardCodeReviewToWorker(ctx context.Context, run domain.Run) bool {
	if ctx != nil && ctx.Value(codeReviewNoForwardKey{}) != nil {
		return false
	}
	return e.CodeReviewInvoker == nil && e.defaultExecutionRunner(run) == "" && e.foreignWorkspaceBind(run)
}

func (e *Engine) codeReviewWorkerBase(run domain.Run) (string, string, error) {
	if e.workspaceLost(run) {
		return "", "", errors.New(e.workspaceLostMessage(run))
	}
	host, _ := e.workspaceBind(run)
	base := e.repo.WorkspaceHostControlURL(host)
	e.mu.Lock()
	token, fallback := e.controlToken, e.fallbackWorkerURL
	e.mu.Unlock()
	if base == "" {
		base = fallback
	}
	if token == "" {
		return "", "", fmt.Errorf("%w：无法转发代码评审请求；请为 API 和 Worker 配置相同的 AGENTFLOW_CONTROL_TOKEN", ErrWorkspaceControlConfiguration)
	}
	if base == "" {
		return "", "", fmt.Errorf("%w：无法转发代码评审请求；工作区所属 Worker (%s) 未公布有效的 AGENTFLOW_CONTROL_URL", ErrWorkspaceControlConfiguration, host)
	}
	return base, token, nil
}

func (e *Engine) forwardCodeReviewControl(ctx context.Context, run domain.Run, payload internalCodeReviewControlRequest, out any) error {
	base, token, err := e.codeReviewWorkerBase(run)
	if err != nil {
		return err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/internal/runs/"+url.PathEscape(run.ID)+"/code-review", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(controlTokenHeader, token)
	req.Header.Set("X-Agentflow-CRV-Hop", "1")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("转发代码评审操作失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errObj) == nil && strings.TrimSpace(errObj.Error) != "" {
			if resp.StatusCode == http.StatusBadRequest && errObj.Error == repo.ErrCodeReviewNoFixItems.Error() {
				return repo.ErrCodeReviewNoFixItems
			}
			return errors.New(strings.TrimSpace(errObj.Error))
		}
		if msg := strings.TrimSpace(string(raw)); msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("Worker 拒绝代码评审操作（HTTP %d）", resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
	}
	return nil
}

// HandleCodeReviewControl executes interactive code_review actions on the K8s
// Worker (or peer replica) that owns the run's bound workspace.
func (e *Engine) HandleCodeReviewControl(w http.ResponseWriter, r *http.Request) {
	if !e.ServiceTokenOK(r.Header.Get(controlTokenHeader)) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	runID := strings.TrimSpace(r.PathValue("id"))
	if runID == "" {
		// Support Gin route forwarding where net/http PathValue is unset.
		trimmed := strings.TrimPrefix(r.URL.Path, "/internal/runs/")
		if before, _, ok := strings.Cut(trimmed, "/code-review"); ok {
			if decoded, err := url.PathUnescape(before); err == nil {
				runID = strings.TrimSpace(decoded)
			} else {
				runID = strings.TrimSpace(before)
			}
		}
	}
	if runID == "" {
		http.Error(w, "run id required", http.StatusBadRequest)
		return
	}
	var req internalCodeReviewControlRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	ctx := context.WithValue(r.Context(), codeReviewNoForwardKey{}, true)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeErr := func(status int, err error) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	}
	switch req.Action {
	case "argue":
		if req.Argue == nil {
			http.Error(w, "missing argue payload", http.StatusBadRequest)
			return
		}
		th, err := e.ArgueCodeReviewThread(ctx, req.ActorUserID, req.ActorName, runID, req.NodeID, req.ThreadID, *req.Argue)
		if err != nil {
			writeErr(http.StatusConflict, err)
			return
		}
		_ = json.NewEncoder(w).Encode(th)
	case "start_round":
		if req.StartRound == nil {
			http.Error(w, "missing startRound payload", http.StatusBadRequest)
			return
		}
		rd, err := e.StartCodeReviewRoundWithContext(ctx, req.ActorUserID, runID, req.NodeID, *req.StartRound)
		if err != nil {
			status := http.StatusConflict
			if errors.Is(err, repo.ErrCodeReviewNoFixItems) {
				status = http.StatusBadRequest
			}
			writeErr(status, err)
			return
		}
		_ = json.NewEncoder(w).Encode(rd)
	case "cancel_round":
		rd, err := e.CancelCodeReviewRoundWithContext(ctx, runID, req.NodeID, req.RoundID)
		if err != nil {
			writeErr(http.StatusConflict, err)
			return
		}
		_ = json.NewEncoder(w).Encode(rd)
	case "cross_review":
		if req.CrossReview == nil {
			http.Error(w, "missing crossReview payload", http.StatusBadRequest)
			return
		}
		sess, err := e.RunCrossReviewPass(ctx, req.ActorUserID, runID, req.NodeID, *req.CrossReview)
		if err != nil {
			writeErr(http.StatusConflict, err)
			return
		}
		_ = json.NewEncoder(w).Encode(sess)
	default:
		http.Error(w, "unsupported code review action", http.StatusBadRequest)
	}
}

// reapStaleCodeReviewState heals orphaned fixing rounds or arguing flags left
// behind if a K8s Worker/API Pod was evicted or restarted mid-execution.
func (e *Engine) reapStaleCodeReviewState(runID, nodeID string) {
	session, ok := e.repo.LatestCodeReviewSession(runID, nodeID)
	if !ok {
		return
	}
	now := time.Now().UTC()
	if session.ActiveRoundID != "" || session.Phase == domain.CodeReviewPhaseFixing {
		if session.ActiveRoundID == "" {
			_, _ = e.repo.UpdateCodeReviewSession(session.ID, func(s *domain.CodeReviewSession) error {
				if s.ActiveRoundID == "" && s.Phase == domain.CodeReviewPhaseFixing {
					s.Phase = domain.CodeReviewPhaseDeliberating
				}
				return nil
			})
		} else if rd, found := e.repo.CodeReviewRound(session.ActiveRoundID); !found || rd.Status != domain.CodeReviewRoundRunning {
			_, _ = e.repo.UpdateCodeReviewSession(session.ID, func(s *domain.CodeReviewSession) error {
				if s.ActiveRoundID == session.ActiveRoundID {
					s.ActiveRoundID = ""
					if s.Phase == domain.CodeReviewPhaseFixing {
						s.Phase = domain.CodeReviewPhaseDeliberating
					}
				}
				return nil
			})
		} else if now.Sub(rd.StartedAt) > 60*time.Second {
			_, localActive := e.codeReviewCancels.Load(rd.ID)
			leaseActive := false
			if meta, hasMeta := e.repo.WorkspaceCheckpoint(runID); hasMeta && meta.LeaseToken != "" && meta.LeaseUntil != nil && meta.LeaseUntil.After(now) {
				leaseActive = true
			}
			if !localActive && !leaseActive {
				_, _ = e.repo.FinishCodeReviewRound(rd.ID, func(target *domain.CodeReviewRound) {
					target.Status = domain.CodeReviewRoundFailed
					target.Activity = "执行实例中断，已自动释放修改锁"
					target.Error = "执行节点已重启或中断，锁已自动释放，可重新发起修改"
				}, func(th *domain.CodeReviewThread) *domain.CodeReviewComment {
					if th.Status == domain.CodeReviewThreadFixing {
						th.Status = domain.CodeReviewThreadConfirmedFix
					}
					return nil
				})
			}
		}
	}
	if session.CrossReviewing && now.Sub(session.UpdatedAt) > 4*time.Minute {
		_, _ = e.repo.UpdateCodeReviewSession(session.ID, func(s *domain.CodeReviewSession) error {
			s.CrossReviewing = false
			s.CrossReviewer = ""
			return nil
		})
	}
	ov := e.repo.CodeReviewOverviewBySession(session)
	for _, th := range ov.Threads {
		if th.Arguing && now.Sub(th.UpdatedAt) > 3*time.Minute+30*time.Second {
			_, _ = e.repo.UpdateCodeReviewThread(th.ID, func(target *domain.CodeReviewThread) error {
				target.Arguing = false
				return nil
			})
		}
	}
}

func (e *Engine) codeReviewUpstreamAndReadyCLIs(run domain.Run, nodeID string) (upstreamCoder string, readyCLIs []string) {
	wf := workflowForRun(e.repo, run)
	for _, edge := range wf.Edges {
		if edge.Target != nodeID {
			continue
		}
		for _, pred := range wf.Nodes {
			if pred.ID == edge.Source && pred.Type == "agent" {
				if agent, ok := workflowAgent(e.repo, wf, pred.AgentID); ok {
					if ex, err := resolveNodeExecutor(e.repo, pred, agent); err == nil && ex.Kind != "" {
						upstreamCoder = ex.Kind
						break
					}
				}
			}
		}
		if upstreamCoder != "" {
			break
		}
	}
	if runnerID := e.defaultExecutionRunner(run); runnerID != "" {
		if runner, ok := e.repo.Runner(runnerID); ok && runner.Status == domain.RunnerStatusOnline {
			for _, rt := range runner.Runtimes {
				p := normalizeExecutorKind(rt.Provider)
				if p == "" || p == "terminal" || p == "mock" || rt.Status == domain.RuntimeStatusDisabled {
					continue
				}
				if runtime.PersonalExecutorsOnly() && !runtime.IsPersonalExecutor(p) {
					continue
				}
				if !slices.Contains(readyCLIs, p) {
					readyCLIs = append(readyCLIs, p)
				}
			}
		}
	}
	return upstreamCoder, readyCLIs
}

func (e *Engine) CodeReviewOverview(ctx context.Context, runID, nodeID string) (domain.CodeReviewOverview, error) {
	e.reapStaleCodeReviewState(runID, nodeID)
	run, ok := e.repo.RunState(runID)
	if !ok {
		return domain.CodeReviewOverview{}, fmt.Errorf("运行不存在")
	}
	reviewer, coder := e.defaultCodeReviewExecutors(run, nodeID)
	upstreamCoder, readyCLIs := e.codeReviewUpstreamAndReadyCLIs(run, nodeID)
	session, found := e.repo.LatestCodeReviewSession(runID, nodeID)
	if !found {
		if run.ApprovalReviewWaiting(nodeID) {
			created, err := e.ensureCodeReviewSession(ctx, run, nodeID)
			if err != nil {
				return domain.CodeReviewOverview{}, err
			}
			session = created
			found = true
		} else {
			return domain.CodeReviewOverview{
				Rounds:          []domain.CodeReviewRound{},
				Threads:         []domain.CodeReviewThread{},
				DefaultReviewer: reviewer,
				DefaultCoder:    coder,
				UpstreamCoder:   upstreamCoder,
				ReadyCLIs:       readyCLIs,
			}, nil
		}
	}
	overview := e.repo.CodeReviewOverviewBySession(session)
	overview.DefaultReviewer = reviewer
	overview.DefaultCoder = coder
	overview.UpstreamCoder = upstreamCoder
	overview.ReadyCLIs = readyCLIs
	return overview, nil
}

func (e *Engine) CodeReviewDiff(ctx context.Context, runID, nodeID, mode string, roundNum int, path string) (string, bool, error) {
	run, ok := e.repo.RunState(runID)
	if !ok {
		return "", false, fmt.Errorf("运行不存在")
	}
	if !run.WorkspaceCleanedAt.IsZero() {
		return "", false, fmt.Errorf("工作区已回收，无法读取实时代码差异")
	}
	session, found := e.repo.LatestCodeReviewSession(runID, nodeID)
	if !found {
		var err error
		session, err = e.ensureCodeReviewSession(ctx, run, nodeID)
		if err != nil {
			return "", false, err
		}
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "round":
		overview := e.repo.CodeReviewOverviewBySession(session)
		var target *domain.CodeReviewRound
		for i := range overview.Rounds {
			if overview.Rounds[i].Number == roundNum {
				target = &overview.Rounds[i]
				break
			}
		}
		if target == nil && len(overview.Rounds) > 0 && roundNum <= 0 {
			target = &overview.Rounds[len(overview.Rounds)-1]
		}
		if target == nil {
			return "", false, fmt.Errorf("未找到第 %d 轮修改记录", roundNum)
		}
		return e.DiffRunWorkspaceTrees(ctx, run, target.BeforeTrees, target.AfterTrees, path)
	case "since_initial":
		return e.DiffRunWorkspaceTrees(ctx, run, session.InitialTrees, nil, path)
	default:
		return e.DiffRunWorkspaceTrees(ctx, run, session.BaseTrees, nil, path)
	}
}

func (e *Engine) CreateCodeReviewThread(
	ctx context.Context,
	actorUserID int64,
	actorName, runID, nodeID string,
	req domain.CreateCodeReviewThreadRequest,
) (domain.CodeReviewThread, error) {
	run, ok := e.repo.RunState(runID)
	if !ok {
		return domain.CodeReviewThread{}, fmt.Errorf("运行不存在")
	}
	if !run.ApprovalReviewWaiting(nodeID) {
		return domain.CodeReviewThread{}, fmt.Errorf("当前节点未处于待评审状态")
	}
	session, err := e.ensureCodeReviewSession(ctx, run, nodeID)
	if err != nil {
		return domain.CodeReviewThread{}, err
	}
	body := strings.TrimSpace(req.Body)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		firstLine := strings.SplitN(body, "\n", 2)[0]
		runes := []rune(strings.TrimSpace(firstLine))
		if len(runes) > 72 {
			title = string(runes[:72]) + "…"
		} else {
			title = string(runes)
		}
	}
	if title == "" {
		return domain.CodeReviewThread{}, fmt.Errorf("请填写评审内容")
	}
	if body == "" {
		body = title
	}
	status := strings.TrimSpace(req.Status)
	if status != domain.CodeReviewThreadConfirmedFix {
		status = domain.CodeReviewThreadOpen
	}
	agreedFix := strings.TrimSpace(req.AgreedFix)
	if status == domain.CodeReviewThreadConfirmedFix && agreedFix == "" {
		agreedFix = body
	}
	side := strings.ToUpper(strings.TrimSpace(req.Side))
	if side != "LEFT" {
		side = "RIGHT"
	}
	startLine := max(0, req.StartLine)
	endLine := max(startLine, req.EndLine)
	th, err := e.repo.CreateCodeReviewThread(domain.CodeReviewThread{
		SessionID:     session.ID,
		RunID:         runID,
		NodeID:        nodeID,
		Repository:    strings.TrimSpace(req.Repository),
		Path:          strings.Trim(filepath.ToSlash(strings.TrimSpace(req.Path)), "/"),
		Side:          side,
		StartLine:     startLine,
		EndLine:       endLine,
		AnchorSnippet: req.AnchorSnippet,
		Severity:      normalizeReviewSeverity(req.Severity),
		Origin:        "human",
		Status:        status,
		Title:         title,
		AgreedFix:     agreedFix,
	}, domain.CodeReviewComment{
		AuthorKind: domain.CodeReviewAuthorHuman,
		UserID:     actorUserID,
		AuthorName: actorName,
		Body:       body,
	})
	if err != nil {
		return domain.CodeReviewThread{}, err
	}
	if req.AskReviewer {
		return e.ArgueCodeReviewThread(ctx, actorUserID, actorName, runID, nodeID, th.ID, domain.ArgueCodeReviewThreadRequest{
			Model:  req.ReviewerModel,
			Effort: req.Effort,
		})
	}
	e.publish(runID)
	return th, nil
}

func (e *Engine) UpdateCodeReviewThread(runID, nodeID, threadID string, req domain.UpdateCodeReviewThreadRequest) (domain.CodeReviewThread, error) {
	run, ok := e.repo.RunState(runID)
	if !ok {
		return domain.CodeReviewThread{}, fmt.Errorf("运行不存在")
	}
	if !run.ApprovalReviewWaiting(nodeID) {
		return domain.CodeReviewThread{}, fmt.Errorf("当前节点未处于待评审状态")
	}
	existing, found := e.repo.CodeReviewThread(threadID)
	if !found || existing.RunID != runID || existing.NodeID != nodeID {
		return domain.CodeReviewThread{}, fmt.Errorf("评审线程不存在")
	}
	updated, err := e.repo.UpdateCodeReviewThread(threadID, func(th *domain.CodeReviewThread) error {
		if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
			th.Title = strings.TrimSpace(*req.Title)
		}
		if req.AgreedFix != nil {
			th.AgreedFix = strings.TrimSpace(*req.AgreedFix)
		}
		if req.WontFixReason != nil {
			th.WontFixReason = strings.TrimSpace(*req.WontFixReason)
		}
		if nextStatus := strings.TrimSpace(req.Status); nextStatus != "" {
			if nextStatus == domain.CodeReviewThreadFixing {
				return fmt.Errorf("不能直接手动设置为 fixing")
			}
			th.Status = nextStatus
			if nextStatus == domain.CodeReviewThreadConfirmedFix && strings.TrimSpace(th.AgreedFix) == "" {
				for i := len(existing.Comments) - 1; i >= 0; i-- {
					if sf := strings.TrimSpace(existing.Comments[i].SuggestedFix); sf != "" {
						th.AgreedFix = sf
						break
					}
				}
				if strings.TrimSpace(th.AgreedFix) == "" {
					th.AgreedFix = th.Title
				}
			}
		}
		return nil
	})
	if err == nil {
		e.publish(runID)
	}
	return updated, err
}

type reviewerArgueVerdict struct {
	Reply         string `json:"reply"`
	Stance        string `json:"stance"` // confirm_fix, wont_fix, resolve, discuss
	AgreedFix     string `json:"agreedFix"`
	WontFixReason string `json:"wontFixReason"`
}

func parseReviewerArgueVerdict(raw string) reviewerArgueVerdict {
	trimmed := strings.TrimSpace(raw)
	out := reviewerArgueVerdict{Reply: trimmed}
	start := strings.LastIndex(trimmed, "```json")
	if start >= 0 {
		rest := trimmed[start+len("```json"):]
		if end := strings.Index(rest, "```"); end >= 0 {
			var parsed reviewerArgueVerdict
			if json.Unmarshal([]byte(strings.TrimSpace(rest[:end])), &parsed) == nil && (parsed.Reply != "" || parsed.Stance != "") {
				if strings.TrimSpace(parsed.Reply) == "" {
					parsed.Reply = strings.TrimSpace(trimmed[:start])
				}
				return parsed
			}
		}
	}
	var direct reviewerArgueVerdict
	if json.Unmarshal([]byte(trimmed), &direct) == nil && (direct.Reply != "" || direct.Stance != "") {
		return direct
	}
	return out
}

func (e *Engine) ArgueCodeReviewThread(
	ctx context.Context,
	actorUserID int64,
	actorName, runID, nodeID, threadID string,
	req domain.ArgueCodeReviewThreadRequest,
) (domain.CodeReviewThread, error) {
	e.reapStaleCodeReviewState(runID, nodeID)
	run, ok := e.repo.RunState(runID)
	if !ok {
		return domain.CodeReviewThread{}, fmt.Errorf("运行不存在")
	}
	if !run.ApprovalReviewWaiting(nodeID) {
		return domain.CodeReviewThread{}, fmt.Errorf("当前节点未处于待评审状态")
	}
	if e.shouldForwardCodeReviewToWorker(ctx, run) {
		var forwarded domain.CodeReviewThread
		err := e.forwardCodeReviewControl(ctx, run, internalCodeReviewControlRequest{
			Action:      "argue",
			ActorUserID: actorUserID,
			ActorName:   actorName,
			NodeID:      nodeID,
			ThreadID:    threadID,
			Argue:       &req,
		}, &forwarded)
		if err == nil {
			e.publish(runID)
		}
		return forwarded, err
	}
	th, found := e.repo.CodeReviewThread(threadID)
	if !found || th.RunID != runID || th.NodeID != nodeID {
		return domain.CodeReviewThread{}, fmt.Errorf("评审线程不存在")
	}
	if th.Arguing {
		return domain.CodeReviewThread{}, fmt.Errorf("该评审线程正在等待 AI 核实回复，请稍候")
	}
	defaultRev, _ := e.defaultCodeReviewExecutors(run, nodeID)
	ex, err := e.ResolveCodeReviewExecutor(req.Model, "", req.Effort, defaultRev)
	if err != nil {
		return domain.CodeReviewThread{}, err
	}

	if msg := strings.TrimSpace(req.Body); msg != "" {
		_, th, err = e.repo.AppendCodeReviewComment(domain.CodeReviewComment{
			ThreadID:   th.ID,
			AuthorKind: domain.CodeReviewAuthorHuman,
			UserID:     actorUserID,
			AuthorName: actorName,
			Body:       msg,
		}, func(target *domain.CodeReviewThread) {
			target.Arguing = true
		})
		if err != nil {
			return domain.CodeReviewThread{}, err
		}
	} else {
		th, err = e.repo.UpdateCodeReviewThread(th.ID, func(target *domain.CodeReviewThread) error {
			target.Arguing = true
			return nil
		})
		if err != nil {
			return domain.CodeReviewThread{}, err
		}
	}
	e.publish(runID)

	wf := workflowForRun(e.repo, run)
	var nodeDef domain.WorkflowNode
	for _, n := range wf.Nodes {
		if n.ID == nodeID {
			nodeDef = n
			break
		}
	}

	var history strings.Builder
	for _, c := range th.Comments {
		who := "审核人"
		if c.AuthorKind == domain.CodeReviewAuthorAIReviewer {
			who = fmt.Sprintf("AI Reviewer (%s)", c.Engine)
		} else if c.AuthorKind == domain.CodeReviewAuthorAICoder {
			who = fmt.Sprintf("AI Coder (%s)", c.Engine)
		}
		history.WriteString(fmt.Sprintf("[%s]:\n%s\n\n", who, c.Body))
	}

	systemPrompt := `你是严谨、客观的代码评审专家（Code Reviewer），正在 PR 评审线程中与人类开发者讨论具体代码问题。
当前为【严格只读取证模式】：你可以读取工作区源码、契约文档和相关调用链核实事实，但**严禁修改任何文件**。
你的原则：
1. 以真实源码证据为准：如果开发者的反驳成立（例如外层已拦截、属于有意取舍或误报），请爽快承认并建议撤回（stance="wont_fix"）；
2. 如果开发者忽略了真实边界/隐患，请指出具体代码位置和触发路径据理力争，或吸纳开发者的约束收敛出最小、最精准的修改方案（stance="confirm_fix" 并给出清晰的 agreedFix）。`

	taskPrompt := fmt.Sprintf(`请核实并回复以下代码评审线程：

- 位置：%s
- 标题：%s
- 当前修改草案：%s
%s
## 线程对话记录
%s
请先在正文给出简明、有代码依据的中文回复，然后在末尾附带如下 JSON 代码块总结你的最新建议态度：
`+"```json\n"+`{"stance":"confirm_fix|wont_fix|resolve|discuss","agreedFix":"若建议修改，给出一句话明确可执行的修改指令","wontFixReason":"若同意不改，简述达成共识的原因"}`+"\n```",
		domain.FormatThreadLocation(th),
		th.Title,
		th.AgreedFix,
		func() string {
			if strings.TrimSpace(th.AnchorSnippet) == "" {
				return ""
			}
			return "- 锚定代码片段：\n```\n" + th.AnchorSnippet + "\n```\n"
		}(),
		history.String(),
	)

	type argueResult struct {
		thread domain.CodeReviewThread
		err    error
	}
	done := make(chan argueResult, 1)
	// Detach AI Reviewer execution from the incoming HTTP request context so
	// cloud load-balancer / K8s Ingress 60s read timeouts never kill a live CLI turn.
	go func(threadID string) {
		argueCtx, cancelArgue := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancelArgue()
		sink := func(ev domain.TelemetryEvent) { e.observe(runID, nodeID, ev) }
		replyRaw, turnErr := e.invokeCodeReviewTurn(argueCtx, actorUserID, run, nodeDef, ex, systemPrompt, taskPrompt, true, sink)
		if turnErr != nil {
			_, _ = e.repo.UpdateCodeReviewThread(threadID, func(target *domain.CodeReviewThread) error {
				target.Arguing = false
				return nil
			})
			e.publish(runID)
			done <- argueResult{err: turnErr}
			return
		}
		verdict := parseReviewerArgueVerdict(replyRaw)
		replyBody := strings.TrimSpace(verdict.Reply)
		if replyBody == "" {
			replyBody = strings.TrimSpace(replyRaw)
		}

		suggestAction := domain.CodeReviewSuggestNone
		switch strings.ToLower(strings.TrimSpace(verdict.Stance)) {
		case "confirm_fix":
			suggestAction = domain.CodeReviewSuggestConfirmFix
		case "wont_fix":
			suggestAction = domain.CodeReviewSuggestWontFix
		case "resolve":
			suggestAction = domain.CodeReviewSuggestResolve
		}

		_, updated, appendErr := e.repo.AppendCodeReviewComment(domain.CodeReviewComment{
			ThreadID:        threadID,
			AuthorKind:      domain.CodeReviewAuthorAIReviewer,
			AuthorName:      ex.Kind + " Reviewer",
			Engine:          ex.Kind,
			Model:           ex.Model,
			Body:            replyBody,
			SuggestedAction: suggestAction,
			SuggestedFix:    strings.TrimSpace(verdict.AgreedFix),
		}, func(target *domain.CodeReviewThread) {
			target.Arguing = false
			if af := strings.TrimSpace(verdict.AgreedFix); af != "" && target.Status != domain.CodeReviewThreadConfirmedFix {
				target.AgreedFix = af
			}
			if suggestAction == domain.CodeReviewSuggestWontFix {
				// When AI Reviewer explicitly concedes after human pushback, mark
				// wont_fix directly with the agreed rationale (still reversible in UI).
				target.Status = domain.CodeReviewThreadWontFix
				if r := strings.TrimSpace(verdict.WontFixReason); r != "" {
					target.WontFixReason = r
				}
			}
		})
		e.publish(runID)
		done <- argueResult{thread: updated, err: appendErr}
	}(th.ID)

	select {
	case res := <-done:
		return res.thread, res.err
	case <-ctx.Done():
		latest, ok := e.repo.CodeReviewThread(th.ID)
		if !ok {
			return th, nil
		}
		return latest, nil
	}
}

func (e *Engine) StartCodeReviewRound(actorUserID int64, runID, nodeID string, req domain.StartCodeReviewRoundRequest) (domain.CodeReviewRound, error) {
	return e.StartCodeReviewRoundWithContext(context.Background(), actorUserID, runID, nodeID, req)
}

func (e *Engine) StartCodeReviewRoundWithContext(ctx context.Context, actorUserID int64, runID, nodeID string, req domain.StartCodeReviewRoundRequest) (domain.CodeReviewRound, error) {
	e.reapStaleCodeReviewState(runID, nodeID)
	run, ok := e.repo.RunState(runID)
	if !ok {
		return domain.CodeReviewRound{}, fmt.Errorf("运行不存在")
	}
	if !run.ApprovalReviewWaiting(nodeID) {
		return domain.CodeReviewRound{}, fmt.Errorf("当前节点未处于待评审状态")
	}
	if sharesWorkspace(run) || !approvalWorkspaceSupported(run) {
		return domain.CodeReviewRound{}, fmt.Errorf("当前运行工作区不支持原位代码修改")
	}
	if e.shouldForwardCodeReviewToWorker(ctx, run) {
		fwdCtx, cancelFwd := context.WithTimeout(ctx, 20*time.Second)
		defer cancelFwd()
		var forwarded domain.CodeReviewRound
		err := e.forwardCodeReviewControl(fwdCtx, run, internalCodeReviewControlRequest{
			Action:      "start_round",
			ActorUserID: actorUserID,
			NodeID:      nodeID,
			StartRound:  &req,
		}, &forwarded)
		if err == nil {
			e.publish(runID)
		}
		return forwarded, err
	}

	ctxInit, cancelInit := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelInit()
	session, err := e.ensureCodeReviewSession(ctxInit, run, nodeID)
	if err != nil {
		return domain.CodeReviewRound{}, err
	}

	defaultRev, defaultCoder := e.defaultCodeReviewExecutors(run, nodeID)
	coderEx, err := e.ResolveCodeReviewExecutor(req.Model, req.Executor, req.Effort, defaultCoder)
	if err != nil {
		return domain.CodeReviewRound{}, err
	}

	token, err := e.BeginConversationWorkspaceUse(runID)
	if err != nil {
		return domain.CodeReviewRound{}, fmt.Errorf("工作区正在被占用，请稍后重试：%w", err)
	}

	_, beforeTrees, snapErr := e.SnapshotRunWorkspaceTrees(ctxInit, run)
	if snapErr != nil {
		_ = e.repo.FinishWorkspaceUse(runID, token, time.Now().UTC(), nil, "")
		return domain.CodeReviewRound{}, fmt.Errorf("捕获修改前工作区快照失败：%w", snapErr)
	}

	autoVerify := session.AutoVerifyFix
	if req.AutoVerifyFix != nil {
		autoVerify = *req.AutoVerifyFix
	}

	round, selectedThreads, err := e.repo.BeginCodeReviewRound(session.ID, domain.CodeReviewRound{
		Executor:      coderEx.Kind,
		Model:         coderEx.Model,
		Effort:        coderEx.Effort,
		ReviewerModel: strings.TrimSpace(req.ReviewerModel),
		AutoVerify:    autoVerify,
		ThreadIDs:     req.ThreadIDs,
		Instruction:   strings.TrimSpace(req.Instruction),
		BeforeTrees:   beforeTrees,
		Activity:      fmt.Sprintf("正在使用 %s 执行第 %d 轮修改…", coderEx.Kind, session.CurrentRound+1),
	})
	if err != nil {
		_ = e.repo.FinishWorkspaceUse(runID, token, time.Now().UTC(), nil, "")
		return domain.CodeReviewRound{}, err
	}

	roundCtx, cancelRound := context.WithCancel(WithConversationWorkspaceToken(context.Background(), token, runID))
	e.codeReviewCancels.Store(round.ID, cancelRound)

	e.updateRun(runID, func(r *domain.Run) {
		if nr := r.Nodes[nodeID]; nr != nil && nr.Status == "waiting_approval" {
			nr.Activity = fmt.Sprintf("正在执行第 %d 轮评审修改（%s）", round.Number, coderEx.Kind)
		}
	})

	go e.runCodeReviewRoundLoop(roundCtx, cancelRound, token, actorUserID, runID, nodeID, round, selectedThreads, coderEx, defaultRev)
	return round, nil
}

func (e *Engine) CancelCodeReviewRound(runID, nodeID, roundID string) (domain.CodeReviewRound, error) {
	return e.CancelCodeReviewRoundWithContext(context.Background(), runID, nodeID, roundID)
}

func (e *Engine) CancelCodeReviewRoundWithContext(ctx context.Context, runID, nodeID, roundID string) (domain.CodeReviewRound, error) {
	round, ok := e.repo.CodeReviewRound(roundID)
	if !ok || round.RunID != runID || round.NodeID != nodeID {
		return domain.CodeReviewRound{}, fmt.Errorf("修改轮次不存在")
	}
	if run, hasRun := e.repo.RunState(runID); hasRun && e.shouldForwardCodeReviewToWorker(ctx, run) {
		fwdCtx, cancelFwd := context.WithTimeout(ctx, 6*time.Second)
		var forwarded domain.CodeReviewRound
		fwdErr := e.forwardCodeReviewControl(fwdCtx, run, internalCodeReviewControlRequest{
			Action:  "cancel_round",
			NodeID:  nodeID,
			RoundID: roundID,
		}, &forwarded)
		cancelFwd()
		if fwdErr == nil {
			e.publish(runID)
			return forwarded, nil
		}
		// Fall through to DB-level settlement if the owning Worker pod is unreachable.
	}
	if cancel, loaded := e.codeReviewCancels.LoadAndDelete(roundID); loaded {
		cancel.(context.CancelFunc)()
	}
	if run, hasRun := e.repo.RunState(runID); hasRun && e.defaultExecutionRunner(run) != "" {
		// Ensure cancellation works across K8s API replicas when backed by a Runner pool.
		cancelCtx, cancelFn := context.WithTimeout(context.Background(), 5*time.Second)
		_ = e.stopGuidedNodeRunnerTasks(cancelCtx, runID, nodeID)
		cancelFn()
	}
	if round.Status != domain.CodeReviewRoundRunning {
		return round, nil
	}
	settled, err := e.repo.FinishCodeReviewRound(roundID, func(rd *domain.CodeReviewRound) {
		rd.Status = domain.CodeReviewRoundCancelled
		rd.Activity = "已取消本轮修改"
		rd.Error = "用户取消了本轮修改"
	}, func(th *domain.CodeReviewThread) *domain.CodeReviewComment {
		if th.Status == domain.CodeReviewThreadFixing {
			th.Status = domain.CodeReviewThreadConfirmedFix
		}
		return nil
	})
	e.updateRun(runID, func(r *domain.Run) {
		if nr := r.Nodes[nodeID]; nr != nil && nr.Status == "waiting_approval" {
			nr.Activity = "等待代码评审与修订"
		}
	})
	return settled, err
}

type deltaVerifyResult struct {
	Summary  string `json:"summary"`
	Verified []struct {
		ThreadID string `json:"threadId"`
		Passed   bool   `json:"passed"`
		Note     string `json:"note"`
	} `json:"verified"`
}

func parseDeltaVerifyResult(raw string) (deltaVerifyResult, bool) {
	trimmed := strings.TrimSpace(raw)
	if start := strings.LastIndex(trimmed, "```json"); start >= 0 {
		rest := trimmed[start+len("```json"):]
		if end := strings.Index(rest, "```"); end >= 0 {
			trimmed = strings.TrimSpace(rest[:end])
		}
	}
	var out deltaVerifyResult
	if json.Unmarshal([]byte(trimmed), &out) == nil && (len(out.Verified) > 0 || out.Summary != "") {
		return out, true
	}
	return deltaVerifyResult{}, false
}

func (e *Engine) runCodeReviewRoundLoop(
	ctx context.Context,
	cancel context.CancelFunc,
	leaseToken string,
	actorUserID int64,
	runID, nodeID string,
	round domain.CodeReviewRound,
	threads []domain.CodeReviewThread,
	coderEx domain.ExecutorDefinition,
	defaultReviewer string,
) {
	defer cancel()
	defer e.codeReviewCancels.Delete(round.ID)
	defer func() {
		_ = e.repo.FinishWorkspaceUse(runID, leaseToken, time.Now().UTC(), nil, "")
	}()

	stopRenew := make(chan struct{})
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopRenew:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = e.RenewConversationWorkspaceUse(runID, leaseToken)
			}
		}
	}()
	defer close(stopRenew)

	run, ok := e.repo.RunState(runID)
	if !ok {
		return
	}
	wf := workflowForRun(e.repo, run)
	var nodeDef domain.WorkflowNode
	for _, n := range wf.Nodes {
		if n.ID == nodeID {
			nodeDef = n
			break
		}
	}

	var itemsBuilder strings.Builder
	for i, th := range threads {
		fixSpec := strings.TrimSpace(th.AgreedFix)
		if fixSpec == "" {
			fixSpec = th.Title
		}
		itemsBuilder.WriteString(fmt.Sprintf("%d. [%s] `%s` — **%s**\n   - 确认修改要求：%s\n",
			i+1, th.ID, domain.FormatThreadLocation(th), th.Title, fixSpec))
		if len(th.Comments) > 0 {
			last := th.Comments[len(th.Comments)-1]
			itemsBuilder.WriteString(fmt.Sprintf("   - 最近讨论上下文：%s\n", strings.ReplaceAll(strings.TrimSpace(last.Body), "\n", " ")))
		}
	}

	systemPrompt := `你是负责落地代码评审修订的工程师（Code Review Fixer）。
请严格按照下方已确认的评审修改清单，在当前工作区原位做最小、精准的代码修改，并运行受影响模块的编译或针对性单测验证。
硬性约束：
1. 严禁执行 git commit、git push、git checkout/switch 切换分支，严禁修改 .agentflow 目录；
2. 未列入清单的其他业务逻辑与并行端改动必须完整保留，禁止做无关的全局格式化或重构；
3. 完成后简要总结每项修改的文件位置和实际执行的验证命令与结果。`

	var promptBuilder strings.Builder
	promptBuilder.WriteString(fmt.Sprintf("# 代码评审第 %d 轮修订任务\n\n", round.Number))
	if itemsBuilder.Len() > 0 {
		promptBuilder.WriteString("## 已确认待修改清单\n\n" + itemsBuilder.String() + "\n")
	}
	if round.Instruction != "" {
		promptBuilder.WriteString("## 审核人补充全局指令\n\n" + round.Instruction + "\n\n")
	}
	promptBuilder.WriteString("请直接修改工作区对应文件并验证，然后输出本轮修改摘要。")

	sink := func(ev domain.TelemetryEvent) {
		e.observe(runID, nodeID, ev)
		if ev.Message != "" && (ev.Category == "tool" || ev.Category == "model") {
			_ = e.repo.UpdateCodeReviewRoundActivity(round.ID, ev.Message)
		}
	}

	coderOutput, runErr := e.invokeCodeReviewTurn(ctx, actorUserID, run, nodeDef, coderEx, systemPrompt, promptBuilder.String(), false, sink)
	if ctx.Err() != nil {
		_, _ = e.CancelCodeReviewRound(runID, nodeID, round.ID)
		return
	}

	snapCtx, cancelSnap := context.WithTimeout(context.Background(), 15*time.Second)
	_, afterTrees, _ := e.SnapshotRunWorkspaceTrees(snapCtx, run)
	cancelSnap()

	if runErr != nil {
		_, _ = e.repo.FinishCodeReviewRound(round.ID, func(rd *domain.CodeReviewRound) {
			rd.Status = domain.CodeReviewRoundFailed
			rd.AfterTrees = afterTrees
			rd.Error = runErr.Error()
			rd.Activity = "修改执行失败"
		}, func(th *domain.CodeReviewThread) *domain.CodeReviewComment {
			if th.Status == domain.CodeReviewThreadFixing {
				th.Status = domain.CodeReviewThreadConfirmedFix
			}
			return nil
		})
		e.updateRun(runID, func(r *domain.Run) {
			if nr := r.Nodes[nodeID]; nr != nil && nr.Status == "waiting_approval" {
				nr.Activity = fmt.Sprintf("第 %d 轮修改失败，等待重试或调整", round.Number)
			}
		})
		return
	}

	summary := strings.TrimSpace(coderOutput)
	if len([]rune(summary)) > 600 {
		summary = string([]rune(summary)[:600]) + "…"
	}

	var deltaResults map[string]struct {
		passed bool
		note   string
	}
	reviewerKind := defaultReviewer
	if round.AutoVerify && len(threads) > 0 {
		verifyCtx, cancelVerify := context.WithTimeout(ctx, 2*time.Minute)
		interdiff, _, diffErr := e.DiffRunWorkspaceTrees(verifyCtx, run, round.BeforeTrees, afterTrees, "")
		if diffErr == nil && strings.TrimSpace(interdiff) != "" {
			if revEx, revErr := e.ResolveCodeReviewExecutor(round.ReviewerModel, "", "", nonEmpty(defaultReviewer, coderEx.Kind)); revErr == nil {
				reviewerKind = revEx.Kind
				_ = e.repo.UpdateCodeReviewRoundActivity(round.ID, fmt.Sprintf("正在使用 %s 复核本轮增量改动…", revEx.Kind))
				verifySys := "你是只读代码复核员，仅核对本轮增量 Diff 是否落实了指定的待修改项，严禁修改任何文件。只返回 JSON 代码块。"
				verifyTask := fmt.Sprintf("待核对项：\n%s\n\n本轮增量 Diff：\n```diff\n%s\n```\n\n请严格输出如下 JSON 代码块：\n```json\n{\"summary\":\"一句话复核摘要\",\"verified\":[{\"threadId\":\"线程ID\",\"passed\":true,\"note\":\"核对说明\"}]}\n```",
					itemsBuilder.String(), clipReviewDiff(interdiff, 48000))
				if rawVerify, vErr := e.invokeCodeReviewTurn(verifyCtx, actorUserID, run, nodeDef, revEx, verifySys, verifyTask, true, sink); vErr == nil {
					if parsed, ok := parseDeltaVerifyResult(rawVerify); ok {
						if parsed.Summary != "" {
							summary = parsed.Summary
						}
						deltaResults = make(map[string]struct {
							passed bool
							note   string
						}, len(parsed.Verified))
						for _, item := range parsed.Verified {
							deltaResults[strings.TrimSpace(item.ThreadID)] = struct {
								passed bool
								note   string
							}{passed: item.Passed, note: strings.TrimSpace(item.Note)}
						}
					}
				}
			}
		}
		cancelVerify()
	}

	_, _ = e.repo.FinishCodeReviewRound(round.ID, func(rd *domain.CodeReviewRound) {
		rd.Status = domain.CodeReviewRoundSucceeded
		rd.AfterTrees = afterTrees
		rd.Summary = summary
		rd.Activity = "本轮修改已完成"
	}, func(th *domain.CodeReviewThread) *domain.CodeReviewComment {
		th.LastFixedRound = round.Number
		if check, exists := deltaResults[th.ID]; exists {
			if check.passed {
				th.Status = domain.CodeReviewThreadFixedPendingCheck
				return &domain.CodeReviewComment{
					AuthorKind:      domain.CodeReviewAuthorAIReviewer,
					AuthorName:      reviewerKind + " 增量复核",
					Engine:          reviewerKind,
					Body:            fmt.Sprintf("Round #%d 增量复核通过：%s", round.Number, nonEmpty(check.note, "已按约定完成修改。")),
					SuggestedAction: domain.CodeReviewSuggestResolve,
				}
			}
			th.Status = domain.CodeReviewThreadConfirmedFix
			return &domain.CodeReviewComment{
				AuthorKind:      domain.CodeReviewAuthorAIReviewer,
				AuthorName:      reviewerKind + " 增量复核",
				Engine:          reviewerKind,
				Body:            fmt.Sprintf("Round #%d 增量复核未完全通过：%s", round.Number, nonEmpty(check.note, "仍有遗漏，请继续修订。")),
				SuggestedAction: domain.CodeReviewSuggestConfirmFix,
			}
		}
		th.Status = domain.CodeReviewThreadFixedPendingCheck
		return &domain.CodeReviewComment{
			AuthorKind: domain.CodeReviewAuthorAICoder,
			AuthorName: coderEx.Kind + " Coder",
			Engine:     coderEx.Kind,
			Model:      coderEx.Model,
			Body:       fmt.Sprintf("已在 Round #%d 执行修改。", round.Number),
		}
	})

	e.updateRun(runID, func(r *domain.Run) {
		if nr := r.Nodes[nodeID]; nr != nil && nr.Status == "waiting_approval" {
			nr.Activity = fmt.Sprintf("等待代码评审与修订（已完成第 %d 轮修改）", round.Number)
			e.event(r, nodeID, "code_review.round_completed", fmt.Sprintf("第 %d 轮评审修改已完成（%s）", round.Number, coderEx.Kind))
		}
	})
}

func clipReviewDiff(diff string, limit int) string {
	if len(diff) <= limit {
		return diff
	}
	return diff[:limit] + "\n... (diff truncated)"
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func (e *Engine) overlayActorCredentials(base runtime.RunCredentials, actorUserID int64) runtime.RunCredentials {
	if actorUserID <= 0 {
		return base
	}
	actor, ok := e.repo.User(actorUserID)
	if !ok {
		return base
	}
	if base.CodexSandboxUser != actorUserID {
		base.CodexSandboxUser = 0
	}
	if strings.TrimSpace(actor.CodexAPIKey) != "" {
		base.Codex = runtime.ProviderCredential{APIKey: actor.CodexAPIKey, BaseURL: actor.CodexBaseURL}
	}
	if strings.TrimSpace(actor.ClaudeCodeAPIKey) != "" {
		base.ClaudeCode = runtime.ProviderCredential{APIKey: actor.ClaudeCodeAPIKey, BaseURL: actor.ClaudeCodeBaseURL}
	}
	if cb := resolveCodeBuddyCredential(e.repo, actorUserID); strings.TrimSpace(cb.APIKey) != "" {
		base.CodeBuddy = cb
	}
	actorCLI := runtime.AgentCLIUserCredentials(actor)
	if len(actorCLI) > 0 {
		if base.AgentCLI == nil {
			base.AgentCLI = map[string]runtime.ProviderCredential{}
		}
		for k, cred := range actorCLI {
			if strings.TrimSpace(cred.APIKey) != "" || len(base.AgentCLI[k].Models) == 0 {
				base.AgentCLI[k] = cred
			}
		}
	}
	return base
}

func (e *Engine) invokeCodeReviewTurn(
	ctx context.Context,
	actorUserID int64,
	run domain.Run,
	node domain.WorkflowNode,
	ex domain.ExecutorDefinition,
	systemPrompt, taskPrompt string,
	readOnly bool,
	sink runtime.EventSink,
) (string, error) {
	if readOnly {
		snapCtx, cancelSnap := context.WithTimeout(ctx, 10*time.Second)
		_, guardTrees, _ := e.SnapshotRunWorkspaceTrees(snapCtx, run)
		cancelSnap()
		if len(guardTrees) > 0 {
			defer func() {
				restoreCtx, cancelRestore := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancelRestore()
				_ = e.RestoreRunWorkspaceTrees(restoreCtx, run, guardTrees)
			}()
		}
	}
	if e.CodeReviewInvoker != nil {
		return e.CodeReviewInvoker(ctx, run, node, ex, systemPrompt, taskPrompt, readOnly)
	}
	if e.defaultExecutionRunner(run) == "" && e.foreignWorkspaceBind(run) {
		return "", fmt.Errorf("%w：当前 API 实例未直接挂载该运行的工作区目录；K8s 分离部署请配置云端 Runner 池执行代码评审", ErrWorkspaceControlConfiguration)
	}
	wf := workflowForRun(e.repo, run)
	roleLabel := "reviewer"
	if !readOnly {
		roleLabel = "coder"
	}
	syntheticAgent := domain.AgentDefinition{
		ID:         fmt.Sprintf("cr-%s-%s-%s", safeRunnerPath(node.ID), roleLabel, safeRunnerPath(ex.Kind)),
		Name:       node.Name + " (" + ex.Kind + ")",
		ExecutorID: ex.Kind,
		Model:      ex.Model,
		Effort:     ex.Effort,
		Prompt:     systemPrompt,
	}
	if baseAgent, ok := workflowAgent(e.repo, wf, node.AgentID); ok {
		syntheticAgent.Rules = baseAgent.Rules
		syntheticAgent.Skills = baseAgent.Skills
	}

	profile := domain.SandboxProfile{}
	if run.WorkflowSnapshot.SandboxSnapshot != nil {
		profile = run.WorkflowSnapshot.SandboxSnapshot.Profile
	} else {
		var found bool
		profile, found = e.repo.WorkflowSandbox(wf.SandboxProfileID)
		if !found {
			return "", fmt.Errorf("sandbox profile %q not found", wf.SandboxProfileID)
		}
	}
	acquireProfile := profile
	if e.defaultExecutionRunner(run) != "" {
		acquireProfile = domain.SandboxProfile{ID: profile.ID + "-runner-staging", Name: profile.Name + " staging", Driver: "local"}
	}
	reqs := runtime.ProviderRequirements(ex.Kind)
	sb, _, err := e.acquireRunEnvironment(ctx, run, acquireProfile, reqs, nil)
	if err != nil {
		return "", err
	}
	sb.setCredentials(e.overlayActorCredentials(sb.credentialSnapshot(), actorUserID))

	invocationID := fmt.Sprintf("cr-%s-%d", safeRunnerPath(node.ID), time.Now().UnixNano())
	options := runtime.InvocationOptions{
		RunID:             run.ID,
		NodeID:            node.ID,
		ReadOnlyWorkspace: readOnly,
		Repositories:      run.RepositoryContexts(),
	}
	effectiveNode := node
	effectiveNode.ArtifactOutputs = nil
	assets := e.resolveAssets(syntheticAgent, run.ExecutionContext.ProjectID, wf.ID, run.ExecutionContext.ResponsibleUserID)

	if cb := sb.credentialSnapshot().CodeBuddy; ex.Kind == "codebuddy" && cb.Sponsored {
		ex = e.sponsoredExecutor(run.ID, ex, cb.SponsoredModels, sink)
	}
	if execMachine := e.defaultExecutionRunner(run); execMachine != "" {
		workspace := runnerWorkspaceRel(run, node.ID)
		return e.dispatchRunnerTask(ctx, execMachine, run, effectiveNode, sb, workspace, ex, syntheticAgent, assets, taskPrompt, invocationID, options, sink)
	}
	repos := run.RepositoryContexts()
	boundAssets, _, bindErr := runtime.PrepareMCPServers(assets, runtime.MCPTarget{
		GitHTTPCredentials: sb.credentialSnapshot().GitHTTPCredentials, ExtraCredentials: sb.credentialSnapshot().Extra,
		RequireCredentials:  true,
		SSHRepositoriesOnly: len(repos) > 0 && len(sshRepositoryURLs(repos)) == len(repos),
	})
	if bindErr != nil {
		return "", bindErr
	}
	return e.runner.Run(ctx, sb, invocationID, ex, syntheticAgent, boundAssets, taskPrompt, options, sink)
}

func (e *Engine) finalizeCodeReviewApproval(
	r *domain.Run,
	wf domain.WorkflowDefinition,
	def domain.WorkflowNode,
	n *domain.NodeRun,
	humanContext string,
	expected *[]NodeExpectation,
) error {
	e.reapStaleCodeReviewState(r.ID, def.ID)
	session, hasSession := e.repo.LatestCodeReviewSession(r.ID, def.ID)
	if hasSession && (session.Phase == domain.CodeReviewPhaseFixing || session.ActiveRoundID != "") {
		if active, ok := e.repo.CodeReviewRound(session.ActiveRoundID); ok && active.Status == domain.CodeReviewRoundRunning {
			return fmt.Errorf("第 %d 轮代码修改正在执行中，请等待修改完成或取消后再结束评审", active.Number)
		}
	}

	canWriteWorkspace := r.ApprovalReviewWaiting(def.ID) && !sharesWorkspace(*r) && approvalWorkspaceSupported(*r)
	var token string
	if canWriteWorkspace {
		var err error
		token, err = e.BeginConversationWorkspaceUse(r.ID)
		if err != nil {
			return fmt.Errorf("工作区正在执行修订，请稍后确认：%w", err)
		}
		defer func() { _ = e.repo.FinishWorkspaceUse(r.ID, token, time.Now().UTC(), nil, "") }()
		if latest, ok := e.repo.RunState(r.ID); !ok || latest.Revision != r.Revision {
			return fmt.Errorf("评审状态已更新，请刷新后重试")
		}
	}

	if !hasSession {
		session = domain.CodeReviewSession{
			ID:      repo.CodeReviewSessionID(r.ID, def.ID, max(1, n.Attempt)),
			RunID:   r.ID,
			NodeID:  def.ID,
			Attempt: max(1, n.Attempt),
			Phase:   domain.CodeReviewPhaseCompleted,
		}
	}
	overview := e.repo.CodeReviewOverviewBySession(session)
	markdown := domain.RenderCodeReviewArtifact(session, overview.Rounds, overview.Threads, humanContext)

	contracts := def.ArtifactOutputs
	if agent, ok := workflowAgent(e.repo, wf, def.AgentID); ok {
		contracts = mergeArtifactContracts(agent.ArtifactOutputs, def.ArtifactOutputs)
	}
	artifactName, artifactPath := "code-review", "code-review.md"
	for _, c := range contracts {
		if strings.HasSuffix(strings.ToLower(c.Path), ".md") || c.MediaType == "text/markdown" || c.MediaType == "" {
			if strings.TrimSpace(c.Name) != "" {
				artifactName = c.Name
			}
			if strings.TrimSpace(c.Path) != "" {
				artifactPath = c.Path
			}
			break
		}
	}

	appendArtifact(r, def.ID, max(1, n.Attempt), artifactName, artifactPath, "text/markdown", []byte(markdown))
	if canWriteWorkspace && runtime.SafeApprovalArtifactPath(artifactPath) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, _ = e.restoreWorkspaceFiles(ctx, *r, []domain.WorkspaceArtifactFile{approvalRestoreFile(artifactPath, markdown)})
		cancel()
	}

	if hasSession {
		_, _ = e.repo.UpdateCodeReviewSession(session.ID, func(s *domain.CodeReviewSession) error {
			s.Phase = domain.CodeReviewPhaseCompleted
			s.ActiveRoundID = ""
			return nil
		})
	}
	if len(*expected) == 0 {
		*expected = []NodeExpectation{{NodeID: def.ID, Status: n.Status, Attempt: n.Attempt, ReworkCount: n.ReworkCount}}
	}
	return nil
}

type crossReviewResultPayload struct {
	Summary  string               `json:"summary"`
	Findings []domain.GateFinding `json:"findings"`
}

func parseCrossReviewJSON(raw string) (string, []domain.GateFinding) {
	trimmed := strings.TrimSpace(raw)
	if start := strings.LastIndex(trimmed, "```json"); start >= 0 {
		rest := trimmed[start+len("```json"):]
		if end := strings.Index(rest, "```"); end >= 0 {
			var parsed crossReviewResultPayload
			if json.Unmarshal([]byte(strings.TrimSpace(rest[:end])), &parsed) == nil && (parsed.Summary != "" || len(parsed.Findings) > 0) {
				return strings.TrimSpace(parsed.Summary), parsed.Findings
			}
		}
	}
	var direct crossReviewResultPayload
	if json.Unmarshal([]byte(trimmed), &direct) == nil && (direct.Summary != "" || len(direct.Findings) > 0) {
		return strings.TrimSpace(direct.Summary), direct.Findings
	}
	return "", nil
}

// RunCrossReviewPass triggers an additional strictly read-only audit pass on
// the current PR diff using a second (typically heterogeneous) local/personal
// CLI such as Cursor, Antigravity, Codex, or Claude Code, appending newly
// discovered issues as line-anchored threads without losing prior discussions.
func (e *Engine) RunCrossReviewPass(
	ctx context.Context,
	actorUserID int64,
	runID, nodeID string,
	req domain.CrossReviewCodeReviewRequest,
) (domain.CodeReviewSession, error) {
	e.reapStaleCodeReviewState(runID, nodeID)
	run, ok := e.repo.RunState(runID)
	if !ok {
		return domain.CodeReviewSession{}, fmt.Errorf("运行不存在")
	}
	if !run.ApprovalReviewWaiting(nodeID) {
		return domain.CodeReviewSession{}, fmt.Errorf("当前节点未处于待评审状态")
	}
	if e.shouldForwardCodeReviewToWorker(ctx, run) {
		var forwarded domain.CodeReviewSession
		err := e.forwardCodeReviewControl(ctx, run, internalCodeReviewControlRequest{
			Action:      "cross_review",
			ActorUserID: actorUserID,
			NodeID:      nodeID,
			CrossReview: &req,
		}, &forwarded)
		if err == nil {
			e.publish(runID)
		}
		return forwarded, err
	}

	session, err := e.ensureCodeReviewSession(ctx, run, nodeID)
	if err != nil {
		return domain.CodeReviewSession{}, err
	}
	if session.Phase == domain.CodeReviewPhaseFixing || session.ActiveRoundID != "" {
		return domain.CodeReviewSession{}, repo.ErrCodeReviewRoundBusy
	}
	if session.CrossReviewing {
		return domain.CodeReviewSession{}, fmt.Errorf("当前正在执行交叉审查 (%s)，请稍候", session.CrossReviewer)
	}

	defaultRev, _ := e.defaultCodeReviewExecutors(run, nodeID)
	ex, err := e.ResolveCodeReviewExecutor(req.Model, req.Executor, req.Effort, defaultRev)
	if err != nil {
		return domain.CodeReviewSession{}, err
	}

	session, err = e.repo.UpdateCodeReviewSession(session.ID, func(s *domain.CodeReviewSession) error {
		if s.CrossReviewing {
			return fmt.Errorf("当前正在执行交叉审查 (%s)，请稍候", s.CrossReviewer)
		}
		s.CrossReviewing = true
		s.CrossReviewer = ex.Kind
		return nil
	})
	if err != nil {
		return domain.CodeReviewSession{}, err
	}
	e.publish(runID)

	wf := workflowForRun(e.repo, run)
	var nodeDef domain.WorkflowNode
	for _, n := range wf.Nodes {
		if n.ID == nodeID {
			nodeDef = n
			break
		}
	}

	type crossOutcome struct {
		sess domain.CodeReviewSession
		err  error
	}
	done := make(chan crossOutcome, 1)
	go func() {
		turnCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		clearFlag := func() {
			updated, _ := e.repo.UpdateCodeReviewSession(session.ID, func(s *domain.CodeReviewSession) error {
				s.CrossReviewing = false
				s.CrossReviewer = ""
				return nil
			})
			session = updated
			e.publish(runID)
		}

		latestRun, exists := e.repo.RunState(runID)
		if !exists {
			clearFlag()
			done <- crossOutcome{err: fmt.Errorf("运行不存在")}
			return
		}

		diffPatch, _, _ := e.CodeReviewDiff(turnCtx, runID, nodeID, "full", 0, "")
		if len(diffPatch) > 96<<10 {
			diffPatch = diffPatch[:96<<10] + "\n... [Diff 已截断，你可在工作区直接只读查阅完整源码]"
		}
		overview := e.repo.CodeReviewOverviewBySession(session)
		var existingList strings.Builder
		for _, th := range overview.Threads {
			existingList.WriteString(fmt.Sprintf("- [%s] `%s` %s\n", th.Status, domain.FormatThreadLocation(th), th.Title))
		}

		systemPrompt := `你是独立交叉代码审查专家（Cross-CLI Second-Opinion Reviewer）。
当前为【严格只读审查模式】：你可以读取工作区任意代码、测试与契约文件进行深度交叉核验，但**严禁修改、新建或删除任何工作区文件**。
你的核心价值是利用异构模型的独立视角，查漏补缺：
1. **切勿重复报告**「已有评审线程」中已经列出的同一处问题；
2. 重点挖掘此前评审漏掉的边界条件、并发竞态、状态一致性、权限/安全漏洞、错误处理遗漏或与上游契约不符的真实缺陷；
3. 若确实未发现新的有价值问题，findings 返回空数组 [] 即可，绝不凑数。`

		var promptBuilder strings.Builder
		promptBuilder.WriteString("请对当前工作区相对基线的改动执行独立交叉代码审查。\n\n")
		if focus := strings.TrimSpace(req.Focus); focus != "" {
			promptBuilder.WriteString("## 审核人指定的交叉审查重点\n" + focus + "\n\n")
		}
		if existingList.Len() > 0 {
			promptBuilder.WriteString("## 已有评审线程（请勿重复报告相同问题）\n" + existingList.String() + "\n")
		}
		if strings.TrimSpace(diffPatch) != "" {
			promptBuilder.WriteString("## 当前代码改动 Diff\n```diff\n" + diffPatch + "\n```\n\n")
		}
		promptBuilder.WriteString("请严格在回复末尾输出如下 JSON 代码块（不要遗漏字段）：\n```json\n" +
			`{"summary":"本次交叉审查的独立结论摘要（1-3句中文）","findings":[{"repository":"","path":"相对文件路径","startLine":10,"endLine":12,"severity":"blocker|major|nit|question","title":"简明问题标题","evidence":"具体代码证据与触发风险分析","suggestedFix":"清晰可执行的最小修改建议"}]}` +
			"\n```")

		replyRaw, invokeErr := e.invokeCodeReviewTurn(turnCtx, actorUserID, latestRun, nodeDef, ex, systemPrompt, promptBuilder.String(), true, nil)
		if invokeErr != nil {
			clearFlag()
			done <- crossOutcome{err: invokeErr}
			return
		}

		summary, findings := parseCrossReviewJSON(replyRaw)
		if summary == "" {
			summary = strings.TrimSpace(replyRaw)
			if len(summary) > 600 {
				summary = summary[:600] + "…"
			}
		}

		added := 0
		for _, f := range findings {
			body := strings.TrimSpace(f.Evidence)
			if body == "" {
				body = f.Title
			}
			suggestedFix := strings.TrimSpace(f.SuggestedFix)
			if suggestedFix != "" {
				body += "\n\n**建议修改方案**：" + suggestedFix
			}
			suggestAction := domain.CodeReviewSuggestNone
			if suggestedFix != "" || normalizeReviewSeverity(f.Severity) == "blocker" || normalizeReviewSeverity(f.Severity) == "major" {
				suggestAction = domain.CodeReviewSuggestConfirmFix
			}
			if _, createErr := e.repo.CreateCodeReviewThread(domain.CodeReviewThread{
				SessionID:  session.ID,
				RunID:      runID,
				NodeID:     nodeID,
				Repository: strings.TrimSpace(f.Repository),
				Path:       strings.Trim(filepath.ToSlash(strings.TrimSpace(f.Path)), "/"),
				Side:       "RIGHT",
				StartLine:  f.StartLine,
				EndLine:    max(f.StartLine, f.EndLine),
				Severity:   normalizeReviewSeverity(f.Severity),
				Origin:     "cross_review",
				Status:     domain.CodeReviewThreadOpen,
				Title:      f.Title,
				AgreedFix:  suggestedFix,
			}, domain.CodeReviewComment{
				AuthorKind:      domain.CodeReviewAuthorAIReviewer,
				AuthorName:      ex.Kind + " Cross-Reviewer",
				Engine:          ex.Kind,
				Model:           ex.Model,
				Body:            body,
				SuggestedAction: suggestAction,
				SuggestedFix:    suggestedFix,
			}); createErr == nil {
				added++
			}
		}

		updated, updErr := e.repo.UpdateCodeReviewSession(session.ID, func(s *domain.CodeReviewSession) error {
			s.CrossReviewing = false
			s.CrossReviewer = ""
			s.Passes = append(s.Passes, domain.CodeReviewPassSummary{
				Engine:    ex.Kind,
				Model:     ex.Model,
				Effort:    ex.Effort,
				Origin:    "cross_review",
				Findings:  added,
				Summary:   summary,
				CreatedAt: time.Now().UTC(),
			})
			return nil
		})
		e.updateRun(runID, func(r *domain.Run) {
			if nr := r.Nodes[nodeID]; nr != nil && nr.Status == "waiting_approval" {
				nr.Activity = fmt.Sprintf("等待代码评审与修订（%s 交叉审查新增 %d 条意见）", ex.Kind, added)
			}
		})
		e.publish(runID)
		done <- crossOutcome{sess: updated, err: updErr}
	}()

	select {
	case res := <-done:
		return res.sess, res.err
	case <-ctx.Done():
		if cur, ok := e.repo.LatestCodeReviewSession(runID, nodeID); ok {
			return cur, nil
		}
		return session, nil
	}
}
