package engine

import (
	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

func (e *Engine) persistControlDecision(runID string, r domain.Run, expected ...NodeExpectation) error {
	if r.Status == "running" {
		r.CancelRequested = false
		r.PauseRequested = false
	}
	// pause_requested is not part of the run snapshot write. Clear it whenever
	// the decision itself released the pause, including a group that stays
	// waiting because nothing was in flight.
	if len(expected) == 0 && !r.PauseRequested && !r.CancelRequested {
		if err := e.repo.ClearRunControl(runID); err != nil {
			return err
		}
	}
	var err error
	if len(expected) > 0 {
		err = e.repo.PutRunAtRevision(r, r.Revision)
	} else {
		err = e.repo.PutRun(r)
	}
	if err != nil {
		return err
	}
	e.publish(runID)
	if e.executes() {
		e.resume(runID)
		return nil
	}
	if r.OwnerInstanceID != "" {
		_ = e.repo.ReleaseRunLease(runID, r.OwnerInstanceID, r.Generation)
	}
	return nil
}

func (e *Engine) Cancel(runID string) error {
	cancelled, err := e.repo.CancelQueuedRun(runID)
	if err != nil {
		return err
	}
	if cancelled {
		e.publish(runID)
		return nil
	}
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if !isLiveStatus(r.Status) {
		if domain.TerminalRunStatus(r.Status) && r.HasActiveNode() {
			e.forceTerminate(runID, "cancelled", "流水线已取消")
			return nil
		}
		return fmt.Errorf("run is not active")
	}
	r, err = e.repo.RequestRunCancel(runID)
	if err != nil {
		return err
	}
	full, _ := e.repo.RunState(runID)
	for _, childID := range childRunIDs(full) {
		if child, ok := e.repo.RunState(childID); ok && isLiveStatus(child.Status) {
			_ = e.Cancel(childID)
		}
	}
	if err := e.cancelRunnerTasksForRun(runID); err != nil {
		return fmt.Errorf("cancel runner tasks: %w", err)
	}
	e.publish(runID)
	// A waiting Run has no active process to acknowledge the request. Settle it
	// synchronously so approval/pause records can always be cancelled from the
	// control-plane-only API process.
	if r.Status == "waiting" {
		e.stopUnownedA2ATasks(full)
		e.forceTerminate(runID, "cancelled", "流水线已取消")
		return nil
	}
	if e.Interrupt(runID) {
		return nil
	}
	e.notifyRunControl(runID)
	// No scheduler goroutine owns this process. A live foreign lease means the
	// owning worker was notified (and will also see the flag on lease renew).
	if r.OwnerInstanceID != "" && r.LeaseUntil.After(time.Now().UTC()) && !e.ownsRun(r) {
		return nil
	}
	r, err = e.acquireLease(r)
	if err != nil {
		return nil
	}
	e.stopUnownedA2ATasks(full)
	e.settleOrphan(runID, "运行已被手动终止（调度协程不存在，可能由服务重启导致）")
	_ = e.repo.ReleaseRunLease(runID, e.instanceID, r.Generation)
	return nil
}

// Pause interrupts the active node without finalising the Run or destroying
// its workspace. The worker settles at a human decision point where an
// operator can add context and continue the interrupted node.
func (e *Engine) Pause(runID string) error {
	r, err := e.repo.RequestRunPause(runID)
	if err != nil {
		return err
	}
	full, _ := e.repo.RunState(runID)
	for _, childID := range childRunIDs(full) {
		if child, ok := e.repo.RunState(childID); ok && child.Status == "running" {
			_ = e.Pause(childID)
		}
	}
	if err := e.cancelRunnerTasksForRun(runID); err != nil {
		return fmt.Errorf("pause runner tasks: %w", err)
	}
	e.publish(runID)
	if e.Interrupt(runID) {
		return nil
	}
	e.notifyRunControl(runID)
	if r.OwnerInstanceID != "" && r.LeaseUntil.After(time.Now().UTC()) && !e.ownsRun(r) {
		return nil
	}
	r, err = e.acquireLease(r)
	if err != nil {
		return nil
	}
	e.stopUnownedA2ATasks(full)
	e.pauseAt(runID, r.Generation, "运行已由用户暂停")
	_ = e.repo.ReleaseRunLease(runID, e.instanceID, r.Generation)
	return nil
}

func (e *Engine) Approve(runID, nodeID, humanContext string, expected ...NodeExpectation) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if e.executes() && e.workspaceBlocked(r) {
		return fmt.Errorf("run %s 的工作区绑定在 %s:%s，请在绑定实例上审批（或清理该 run 的 workspace 绑定后重试）", runID, r.WorkspaceHost, r.WorkspaceRoot)
	}
	if e.executes() {
		var err error
		r, err = e.acquireLease(r)
		if err != nil {
			return err
		}
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		return err
	}
	if err := forbidClosedGongfengIssue(e.repo, r); err != nil {
		return err
	}
	n := r.Nodes[nodeID]
	if n == nil || n.Status != "waiting_approval" {
		return fmt.Errorf("node is not waiting for approval")
	}
	if suggestedRework(workflowForRun(e.repo, r), nodeID, n) != nil {
		return fmt.Errorf("此节点有待确认的返工建议，请确认退回开发节点或重新运行联调")
	}
	canReadOutputs := r.ApprovalReviewWaiting(nodeID) && !sharesWorkspace(r) && approvalWorkspaceSupported(r)
	if n.ApprovalReview != nil && !canReadOutputs {
		return fmt.Errorf("审核工作区当前不可提交")
	}
	var reviewFiles []approvalWorkspaceFile
	if canReadOutputs {
		reviewFiles = approvalWorkspaceFiles(r, nodeID)
	}
	wf := workflowForRun(e.repo, r)
	var approvedNodeDef domain.WorkflowNode
	for _, candidate := range wf.Nodes {
		if candidate.ID == nodeID {
			approvedNodeDef = candidate
			break
		}
	}
	if approvedNodeDef.IsCodeReview() {
		if err := e.finalizeCodeReviewApproval(&r, wf, approvedNodeDef, n, humanContext, &expected); err != nil {
			return err
		}
	} else if n.ApprovalReview != nil || len(reviewFiles) != 0 {
		token, err := e.BeginConversationWorkspaceUse(runID)
		if err != nil {
			return fmt.Errorf("请等待 AI 交互结束后再确认：%w", err)
		}
		defer func() { _ = e.repo.FinishWorkspaceUse(runID, token, time.Now().UTC(), nil, "") }()
		if latest, ok := e.repo.RunState(runID); !ok || latest.Revision != r.Revision {
			return fmt.Errorf("审核状态已变化，请刷新后重试")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err = e.publishApprovalReview(ctx, &r, nodeID, reviewFiles); err != nil {
			return err
		}
		if len(expected) == 0 {
			expected = []NodeExpectation{{NodeID: nodeID, Status: n.Status, Attempt: n.Attempt, ReworkCount: n.ReworkCount}}
		}
	}
	n.Status = "succeeded"
	n.FinishedAt = time.Now().UTC()
	note := recordHumanContext(&r, nodeID, "人工批准继续", humanContext)
	decision := "# Approval\n\nApproved by a human gate.\n"
	if note != "" {
		decision += "\n" + note + "\n"
	}
	appendArtifact(&r, nodeID, n.Attempt, "decision", "decision.md", "text/markdown", []byte(decision))
	e.event(&r, nodeID, "gate.approved", "人工门禁已通过")
	appendControlTelemetry(&r, nodeID, "gate.approved", "人工门禁已通过")
	r.Status = "running"
	return e.persistControlDecision(runID, r, expected...)
}

// Pass marks a failed (or paused) node as succeeded so downstream can
// continue without re-executing it. Operators use this after onFailure=fail,
// when reject reworks are exhausted, or when a hard script is paused
// mid-execution and retrying from scratch won't help (e.g. an environment
// problem) — hard scripts can otherwise stall a run forever.
func (e *Engine) Pass(runID, nodeID, humanContext string, expected ...NodeExpectation) error {
	if err := e.pass(runID, nodeID, humanContext, expected...); err != nil {
		return err
	}
	e.resumeParentAfterChildRecovery(runID)
	return nil
}

func (e *Engine) pass(runID, nodeID, humanContext string, expected ...NodeExpectation) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if e.executes() && e.workspaceBlocked(r) {
		return fmt.Errorf("run %s 的工作区绑定在 %s:%s，请在绑定实例上通过该节点（或清理该 run 的 workspace 绑定后重试）", runID, r.WorkspaceHost, r.WorkspaceRoot)
	}
	if e.executes() {
		var err error
		r, err = e.acquireLease(r)
		if err != nil {
			return err
		}
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		return err
	}
	if err := forbidClosedGongfengIssue(e.repo, r); err != nil {
		return err
	}
	if nodeID == "" {
		nodeID = resumeNodeID(r)
	}
	n := r.Nodes[nodeID]
	if n == nil {
		return fmt.Errorf("pass node not found")
	}
	// A hard script parked at waiting_approval because a human paused the
	// run mid-execution (see nodeCancelled/pauseAt) can also be passed
	// manually: resuming would just re-run the script from scratch, which
	// doesn't help when it's stuck on something a retry can't fix.
	pausedScript := r.Status == "waiting" && r.PauseRequested && n.Status == "waiting_approval"
	if !pausedScript {
		if isLiveStatus(r.Status) {
			return fmt.Errorf("run is still active")
		}
		if r.Status != "failed" || n.Status != "failed" {
			return fmt.Errorf("only a failed node on a failed run can be passed")
		}
	}
	wf := workflowForRun(e.repo, r)
	var def domain.WorkflowNode
	found := false
	for _, node := range wf.Nodes {
		if node.ID == nodeID {
			def, found = node, true
			break
		}
	}
	if !found || !isScriptNode(def) {
		return fmt.Errorf("only a failed script node can be passed")
	}
	n.Status = "succeeded"
	n.FinishedAt = time.Now().UTC()
	n.Activity = "人工通过，未重新执行"
	note := recordHumanContext(&r, nodeID, "人工通过该节点，继续下游", humanContext)
	decisionReason := "after the node failed"
	if pausedScript {
		decisionReason = "while the run was paused mid-execution"
	}
	decision := fmt.Sprintf("# Pass\n\nManually passed by a human %s.\n", decisionReason)
	if note != "" {
		decision += "\n" + note + "\n"
	}
	appendArtifact(&r, nodeID, n.Attempt, "decision", "decision.md", "text/markdown", []byte(decision))
	e.event(&r, nodeID, "node.passed", "人工通过该节点，继续下游")
	appendControlTelemetry(&r, nodeID, "node.passed", "人工通过该节点，继续下游")
	r.CancelRequested = false
	r.PauseRequested = false
	r.Status = "running"
	markRunRelationsRunning(e.repo, r)
	return e.persistControlDecision(runID, r, expected...)
}

func (e *Engine) Reject(runID string, req domain.RejectRequest, expected ...NodeExpectation) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if e.executes() && e.workspaceBlocked(r) {
		return fmt.Errorf("run %s 的工作区绑定在 %s:%s，请在绑定实例上打回（或清理该 run 的 workspace 绑定后重试）", runID, r.WorkspaceHost, r.WorkspaceRoot)
	}
	if e.executes() {
		var err error
		r, err = e.acquireLease(r)
		if err != nil {
			return err
		}
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		return err
	}
	if err := forbidClosedGongfengIssue(e.repo, r); err != nil {
		return err
	}
	wf := workflowForRun(e.repo, r)
	if req.UseSuggestedTargets {
		result := suggestedRework(wf, req.NodeID, r.Nodes[req.NodeID])
		if result == nil || req.TargetID != "" {
			return fmt.Errorf("当前节点没有可确认的返工建议")
		}
		for _, target := range result.ReworkTargets {
			if r.Nodes[target] == nil {
				return fmt.Errorf("返工节点 %s 在本次运行中不可用", target)
			}
		}
		reason := "人工确认联调返工：" + result.Reason
		feedback := recordHumanContext(&r, req.NodeID, reworkFeedback(result), req.Context)
		return e.rejectNodes(&r, wf, req.NodeID, result.ReworkTargets, req.NodeID, feedback, reason, expected...)
	}
	target := req.TargetID
	if target == "" {
		for _, n := range wf.Nodes {
			if n.ID == req.NodeID {
				target = n.RejectTo
			}
		}
	}
	if target == "" {
		return fmt.Errorf("reject target is required")
	}
	if r.Nodes[target] == nil {
		return fmt.Errorf("reject target not found")
	}
	for _, n := range wf.Nodes {
		if n.ID == req.NodeID && n.MaxReworks > 0 && fixedReworkCount(r.Nodes[target]) >= n.MaxReworks {
			return fmt.Errorf("rework limit reached")
		}
	}
	feedback := recordHumanContext(&r, req.NodeID, req.Reason, req.Context)
	return e.rejectNodes(&r, wf, req.NodeID, []string{target}, "", feedback, req.Reason, expected...)
}

func (e *Engine) rejectNodes(r *domain.Run, wf domain.WorkflowDefinition, source string, targets []string, budgetGate, feedback, reason string, expected ...NodeExpectation) error {
	reset := reworkNodes(wf, targets)
	if budgetGate == "" {
		overlayLatestNodeBindings(e.repo, r, reset)
	}
	stale, interrupted := resetReworkNodes(r, reset, targets, budgetGate, feedback)
	e.recordRework(r, source, targets, reason)
	r.Status = "running"
	if err := e.persistControlDecision(r.ID, *r, expected...); err != nil {
		return err
	}
	e.cancelLiveChildRuns(stale)
	e.cancelNodeExecutions(r.ID, interrupted)
	return nil
}

func reworkNodes(wf domain.WorkflowDefinition, targets []string) map[string]bool {
	reset := make(map[string]bool)
	for _, target := range targets {
		reset[target] = true
		for id := range descendants(wf, target) {
			reset[id] = true
		}
	}
	return reset
}

func resetReworkNodes(r *domain.Run, reset map[string]bool, targets []string, budgetGate, feedback string) ([]string, map[string]bool) {
	var stale []string
	interrupted := map[string]bool{}
	for id := range reset {
		if nr := r.Nodes[id]; nr != nil {
			stale = append(stale, nr.ChildRunID)
			if nr.Status == "running" || nr.Status == "pending_input" {
				// A parallel sibling still running inside the reset range: its
				// attempt is abandoned, and the rerun must count as a new attempt
				// rather than continue the interrupted one.
				interrupted[id] = true
				nr.Activity = ""
			}
			nr.Status = "pending"
			nr.Error = ""
			nr.Output = ""
			nr.ChildRunID = ""
			nr.FinishedAt = time.Time{}
			nr.Feedback = ""
		}
	}
	for _, target := range targets {
		nr := r.Nodes[target]
		nr.ReworkCount++
		if budgetGate != "" {
			if nr.ReworksByGate == nil {
				nr.ReworksByGate = make(map[string]int)
			}
			nr.ReworksByGate[budgetGate]++
		}
		nr.Feedback = feedback
	}
	return stale, interrupted
}

func fixedReworkCount(n *domain.NodeRun) int {
	count := n.ReworkCount
	for _, attributed := range n.ReworksByGate {
		count -= attributed
	}
	return max(0, count)
}

func suggestedRework(wf domain.WorkflowDefinition, nodeID string, n *domain.NodeRun) *domain.GateResult {
	if n == nil || n.Status != "waiting_approval" || n.GateResult == nil || n.GateResult.Decision != "rework" || len(n.GateResult.ReworkTargets) == 0 {
		return nil
	}
	for _, node := range wf.Nodes {
		if node.ID == nodeID && len(node.ReworkTargets) > 0 {
			if _, _, accepted := applyGateResult(n.GateResult, node); accepted {
				return n.GateResult
			}
			break
		}
	}
	return nil
}

func (e *Engine) recordRework(r *domain.Run, nodeID string, targets []string, reason string) {
	message := fmt.Sprintf("打回到 %s：%s", strings.Join(targets, "、"), reason)
	e.event(r, nodeID, "gate.rejected", message)
	appendControlTelemetry(r, nodeID, "gate.rejected", message)
}

// Retry reopens a stopped workflow or retries a waiting node in a live branch,
// preserving the original run, succeeded upstream nodes, and their artifacts.
// A manual retry grants exactly one extra attempt when the node has exhausted
// its configured automatic attempts. Empty nodeID resumes from the interrupted node.
func (e *Engine) Retry(runID, nodeID, reason, humanContext string, expected ...NodeExpectation) error {
	return e.RetryContext(context.Background(), runID, nodeID, reason, humanContext, expected...)
}

// RetryContext reuses the caller's workspace lease while restoring a reclaimed run.
func (e *Engine) RetryContext(ctx context.Context, runID, nodeID, reason, humanContext string, expected ...NodeExpectation) error {
	if nodeID != "" {
		run, ok := e.repo.RunState(runID)
		if ok && canRetryLiveBranch(run, nodeID) && run.OwnerInstanceID != "" &&
			run.LeaseUntil.After(time.Now().UTC()) && !e.ownsRun(run) {
			if err := checkNodeExpectation(run, expected); err != nil {
				return err
			}
			node := run.Nodes[nodeID]
			return e.forwardNodeControl(ctx, run, "retry-node", "重跑节点", nodeRetryRequest{
				Expected: NodeExpectation{NodeID: nodeID, Status: node.Status, Attempt: node.Attempt, ReworkCount: node.ReworkCount},
				Reason:   reason,
				Context:  humanContext,
			})
		}
	}
	if err := e.retryContext(ctx, runID, nodeID, reason, humanContext, "", expected...); err != nil {
		return err
	}
	e.resumeParentAfterChildRecoveryContext(ctx, runID)
	return nil
}

func canRetryLiveBranch(run domain.Run, nodeID string) bool {
	node := run.Nodes[nodeID]
	return run.Status == "running" && node != nil && node.Status == "waiting_approval" &&
		len(run.WorkflowSnapshot.Nodes) > 0 && !run.CancelRequested && !run.PauseRequested && run.WorkspaceCleanedAt.IsZero()
}

// cancelLiveChildRuns stops child SOP runs whose parent node was reset and no
// longer references them, so they neither keep working nor hold a workspace.
// Callers hold stateMu and Cancel settles through updateRun, which takes it
// too, so the cancellation runs once the caller has released the lock.
func (e *Engine) cancelLiveChildRuns(ids []string) {
	live := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			live = append(live, id)
		}
	}
	if len(live) == 0 {
		return
	}
	go func() {
		for _, id := range live {
			if child, ok := e.repo.RunState(id); ok && isLiveStatus(child.Status) {
				_ = e.Cancel(id)
			}
		}
	}()
}

// resumeParentAfterChildRecovery lets a parent that failed because of this
// child SOP run continue once the child is retried or passed: the parent
// replays its SOP node and follows the recovered child instead of starting a
// new one.
func (e *Engine) resumeParentAfterChildRecovery(childID string) {
	e.resumeParentAfterChildRecoveryContext(context.Background(), childID)
}

func (e *Engine) resumeParentAfterChildRecoveryContext(ctx context.Context, childID string) {
	child, ok := e.repo.RunState(childID)
	if !ok {
		return
	}
	parentID := strings.TrimSpace(child.ExecutionContext.ParentRunID)
	nodeID := strings.TrimSpace(child.ExecutionContext.ParentNodeID)
	if parentID == "" || nodeID == "" {
		return
	}
	parent, ok := e.repo.RunState(parentID)
	if !ok || parent.Status != "failed" {
		return
	}
	nr := parent.Nodes[nodeID]
	if nr == nil || nr.ChildRunID != childID || nr.Status != "failed" {
		return
	}
	pointsAtChild := false
	for _, node := range parent.WorkflowSnapshot.Nodes {
		if node.ID == nodeID {
			pointsAtChild = strings.TrimSpace(node.SOPWorkflowID) == child.WorkflowID
		}
	}
	if !pointsAtChild {
		return
	}
	if err := e.retryContext(ctx, parentID, nodeID, "子 SOP "+childID+" 已恢复，父流程重新接上", "", childID); err != nil {
		log.Printf("resume parent %s after child %s recovery: %v", parentID, childID, err)
		return
	}
	e.resumeParentAfterChildRecoveryContext(ctx, parentID)
}

func (e *Engine) retryContext(ctx context.Context, runID, nodeID, reason, humanContext, keepChildRunID string, expected ...NodeExpectation) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if e.executes() && e.workspaceBlocked(r) {
		return fmt.Errorf("run %s 的工作区绑定在 %s:%s，请在绑定实例上重试（或清理该 run 的 workspace 绑定后重试）", runID, r.WorkspaceHost, r.WorkspaceRoot)
	}
	if e.executes() {
		var err error
		r, err = e.acquireLease(r)
		if err != nil {
			return err
		}
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		return err
	}
	if err := forbidClosedGongfengIssue(e.repo, r); err != nil {
		return err
	}
	explicitNode := nodeID != ""
	if nodeID == "" {
		nodeID = resumeNodeID(r)
	}
	if r.Nodes[nodeID] == nil {
		return fmt.Errorf("retry node not found")
	}
	if len(r.WorkflowSnapshot.Nodes) > 0 {
		found := false
		for _, node := range r.WorkflowSnapshot.Nodes {
			if node.ID == nodeID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("retry node is not in the current SOP")
		}
	}
	wf := r.WorkflowSnapshot
	reset := descendants(wf, nodeID)
	reset[nodeID] = true
	liveBranchRetry := explicitNode && canRetryLiveBranch(r, nodeID) && e.ownsRun(r)
	if liveBranchRetry {
		for id := range reset {
			if nr := r.Nodes[id]; nr != nil && (nr.Status == "running" || nr.Status == "pending_input") {
				return fmt.Errorf("cannot retry node %s while dependent node %s is still active", nodeID, id)
			}
		}
	}
	waitingRetry := r.Status == "waiting" && r.Nodes[nodeID].Status == "waiting_approval"
	replaySucceeded := r.Status == "succeeded"
	if !liveBranchRetry && (r.Status == "running" || r.HasActiveNode()) {
		return fmt.Errorf("run is still active")
	}
	if !liveBranchRetry && r.Status != "waiting" && r.Status != "failed" && r.Status != "cancelled" && !replaySucceeded {
		return fmt.Errorf("only failed, cancelled, waiting, or succeeded replay decisions can be resumed")
	}
	if explicitNode && !replayUpstreamSucceeded(r, nodeID) {
		return fmt.Errorf("cannot replay node %s: an upstream node has not succeeded", nodeID)
	}
	cleaned := !r.WorkspaceCleanedAt.IsZero()
	if (r.Status == "cancelled" || cleaned) && !explicitNode && !replaySucceeded {
		return fmt.Errorf("run workspace has been cleaned or scheduled for cleanup; this run can no longer be retried")
	}
	if err := e.validateExecutionReconnect(r, nodeID); err != nil {
		return err
	}
	if cleaned {
		if err := e.restoreCheckpointBeforeExecution(ctx, r); err != nil {
			return err
		}
		r, _ = e.repo.RunState(runID)

		if runnerID := e.defaultExecutionRunner(r); runnerID != "" {
			cleanupID := "rt-cleanup-" + safeRunnerPath(runID)
			if task, exists := e.repo.RunnerTask(cleanupID); exists {
				switch task.Status {
				case domain.RunnerTaskQueued:
					if err := e.repo.CancelRunnerTask(cleanupID, time.Now().UTC()); err != nil {
						return err
					}
				case domain.RunnerTaskLeased, domain.RunnerTaskRunning:
					return fmt.Errorf("run workspace cleanup is still active; retry after it finishes")
				}
			}
		}
		if err := e.repo.ResetRunWorkspaceCleanup(runID); err != nil {
			return err
		}
		r.WorkspaceCleanedAt = time.Time{}
		if e.executes() {
			if err := e.releaseRunEnvironment(runID, false); err != nil {
				log.Printf("discard run sandbox %s: %v", runID, err)
			}
			e.sandboxes.DiscardRunContainer(context.Background(), runID)
		}
	}
	for i := range r.WorkflowSnapshot.Nodes {
		n := &r.WorkflowSnapshot.Nodes[i]
		if n.ID == nodeID && n.MaxAttempts <= r.Nodes[nodeID].Attempt {
			n.MaxAttempts = r.Nodes[nodeID].Attempt + 1
		}
	}
	if strings.TrimSpace(reason) == "" {
		if waitingRetry {
			reason = "对话轮次用尽后人工确认重试"
		} else if replaySucceeded {
			reason = "从指定节点重跑"
		} else {
			reason = "从中断处继续"
		}
	}
	if !liveBranchRetry && e.executes() && len(reset) >= len(wf.Nodes) {
		// Replaying the whole SOP against the previous attempt's container
		// inherits whatever that attempt broke or filled up, and the container
		// would otherwise survive until the run finally succeeds. Dropping the
		// handle first releases the workspace flock so the removal is safe;
		// ensureStarted rebuilds a clean container on the next exec.
		if err := e.releaseRunEnvironment(runID, false); err != nil {
			log.Printf("discard run sandbox %s: %v", runID, err)
		}
		e.sandboxes.DiscardRunContainer(context.Background(), runID)
	}
	// Parallel branches stopped together with this one by a cancel are not
	// failures of their own: resume them as well, or nothing would schedule
	// them again and the run would never settle. This happens after the
	// whole-SOP check above so reviving siblings never discards the checkout.
	var revived []string
	for _, node := range r.WorkflowSnapshot.Nodes {
		if liveBranchRetry || reset[node.ID] {
			continue
		}
		if nr := r.Nodes[node.ID]; nr != nil && nr.Status == "cancelled" {
			revived = append(revived, node.Name)
			reset[node.ID] = true
			for id := range descendants(r.WorkflowSnapshot, node.ID) {
				reset[id] = true
			}
		}
	}
	overlayLatestNodeBindings(e.repo, &r, reset)
	for _, node := range r.WorkflowSnapshot.Nodes {
		if node.ID == nodeID && isScriptNode(node) {
			humanContext = ""
			break
		}
	}
	note := recordHumanContext(&r, nodeID, reason, humanContext)
	var stale []string
	for id := range reset {
		if nr := r.Nodes[id]; nr != nil {
			if nr.ChildRunID != keepChildRunID {
				stale = append(stale, nr.ChildRunID)
			}
			nr.Status = "pending"
			nr.Error = ""
			nr.Output = ""
			nr.ChildRunID = ""
			if id == nodeID {
				nr.ChildRunID = keepChildRunID
			}
			nr.FinishedAt = time.Time{}
			if id == nodeID {
				nr.Feedback = note
			} else {
				nr.Feedback = ""
			}
		}
	}
	retryLabel := "从中断处继续"
	if explicitNode {
		retryLabel = "从指定节点重跑"
	}
	e.event(&r, nodeID, "node.retry_requested", retryLabel+"："+note)
	if len(revived) > 0 {
		e.event(&r, "", "node.retry_requested", "一并恢复被取消的并行分支："+strings.Join(revived, "、"))
	}
	appendControlTelemetry(&r, nodeID, "node.retry_requested", retryLabel+"："+strings.TrimSpace(reason))
	if liveBranchRetry {
		// Keep the live scheduler and its lease. Its next graph read will pick
		// up this branch; the revision check protects a concurrent pause/cancel.
		if err := e.repo.PutRunAtRevision(r, r.Revision); err != nil {
			return err
		}
		e.cancelLiveChildRuns(stale)
		e.publish(runID)
		if !e.isRunSchedulerActive(runID) {
			e.resume(runID)
		}
		return nil
	}
	r.CancelRequested = false
	r.PauseRequested = false
	r.Status = "running"
	if issueID := r.ExecutionContext.IssueID; issueID != "" {
		if issue, found := e.repo.Issue(issueID); found && issue.Status != "done" && issue.Status != "closed" {
			issue.Status = "in_progress"
			issue.UpdatedAt = time.Now().UTC()
			_ = e.repo.PutIssue(issue)
		}
	}
	if taskID := r.ExecutionContext.TaskID; taskID != "" {
		if task, found := e.repo.Task(taskID); found {
			task.Status = "running"
			task.UpdatedAt = time.Now().UTC()
			_ = e.repo.PutTask(task)
		}
	}
	e.cancelLiveChildRuns(stale)
	return e.persistControlDecision(runID, r, expected...)
}

// ResumePaused continues every node interrupted by an operator pause. It is a
// separate operation from Retry so ordinary approval gates remain untouched.
// Child SOP runs paused together with the parent are resumed with it.
// Children are resumed first so a resumed parent never waits on a child that
// is still paused.
func (e *Engine) ResumePaused(runID, humanContext string, expected ...NodeExpectation) error {
	return e.ResumePausedContext(context.Background(), runID, humanContext, expected...)
}

// ResumePausedContext retains workspace ownership while restoring a paused SOP.
func (e *Engine) ResumePausedContext(ctx context.Context, runID, humanContext string, expected ...NodeExpectation) error {
	if len(expected) > 0 {
		r, ok := e.repo.RunState(runID)
		if !ok {
			return fmt.Errorf("run not found")
		}
		if err := checkNodeExpectation(r, expected); err != nil {
			return err
		}
	}
	if r, ok := e.repo.RunState(runID); ok && r.Status == "waiting" && r.PauseRequested {
		for _, nr := range r.Nodes {
			if !isUserPausedNode(nr) || nr.ChildRunID == "" {
				continue
			}
			child, ok := e.repo.RunState(nr.ChildRunID)
			if !ok || !child.PauseRequested {
				continue
			}
			switch child.Status {
			case "running":
				return fmt.Errorf("子 SOP %s 仍在停止当前任务，请稍后再继续", child.ID)
			case "waiting":
				if err := e.ResumePausedContext(ctx, child.ID, humanContext); err != nil {
					return fmt.Errorf("继续子 SOP %s：%w", child.ID, err)
				}
			}
		}
	}
	if err := e.RestoreConversationWorkspaceIfNeeded(ctx, runID); err != nil {
		return err
	}
	return e.resumePaused(runID, humanContext, expected...)
}

// childRunIDs lists the child SOP runs referenced by the run's SOP nodes.
func childRunIDs(r domain.Run) []string {
	ids := make([]string, 0)
	for _, nr := range r.Nodes {
		if nr != nil && nr.ChildRunID != "" {
			ids = append(ids, nr.ChildRunID)
		}
	}
	sort.Strings(ids)
	return ids
}

func (e *Engine) resumePaused(runID, humanContext string, expected ...NodeExpectation) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		return err
	}
	if r.Status != "waiting" || !r.PauseRequested {
		return fmt.Errorf("run is not paused")
	}
	if e.executes() && e.workspaceBlocked(r) {
		return fmt.Errorf("run %s 的工作区绑定在 %s:%s，请在绑定实例上继续", runID, r.WorkspaceHost, r.WorkspaceRoot)
	}
	activeRunnerTasks, err := e.repo.ActiveRunnerTasksForRun(runID)
	if err != nil {
		return fmt.Errorf("check runner tasks: %w", err)
	}
	if len(activeRunnerTasks) > 0 {
		return fmt.Errorf("执行机器仍在停止当前任务，请等待远端进程退出后再继续")
	}
	paused := make([]string, 0)
	for id, nr := range r.Nodes {
		if isUserPausedNode(nr) {
			paused = append(paused, id)
		}
	}
	// Returning from group mode deliberately leaves a pending SOP node, rather
	// than an interrupted worker. Recognize that explicit checkpoint, including
	// records created before this fix, without approving ordinary human gates.
	if len(paused) == 0 && !r.IsWorkspace() {
		for i := len(r.Events) - 1; i >= 0; i-- {
			ev := r.Events[i]
			if ev.Type == "group.sop_restored" {
				if nr := r.Nodes[ev.NodeID]; nr != nil && nr.Status == "pending" && nr.Activity == "切回 SOP，等待继续" && replayUpstreamSucceeded(r, ev.NodeID) {
					paused = append(paused, ev.NodeID)
				}
				break
			}
		}
	}
	if len(paused) == 0 {
		// Pause can land after the active step has already finished: the last
		// node succeeded and the scheduler exited, or group collaboration was
		// already idle. The pause flag is set, but no node is parked at
		// waiting_approval. Continue that graph instead of failing. Ordinary
		// human gates stay blocked — they are not a pause checkpoint.
		resumed, err := resumeUnpausedGraph(&r)
		if err != nil {
			return err
		}
		if !resumed {
			return fmt.Errorf("paused node not found")
		}
		if e.executes() && r.Status == "running" {
			r, err = e.acquireLease(r)
			if err != nil {
				return err
			}
		}
		message := "人工确认直接继续运行"
		if r.IsWorkspace() && r.Status == "waiting" {
			message = "继续自由协作"
		}
		e.event(&r, "", "run.resumed", message)
		appendControlTelemetry(&r, "", "run.resumed", message)
		if r.Status == "running" {
			markRunRelationsRunning(e.repo, r)
		}
		return e.persistControlDecision(runID, r, expected...)
	}
	if e.executes() {
		var err error
		r, err = e.acquireLease(r)
		if err != nil {
			return err
		}
	}
	sort.Strings(paused)
	nodes := make(map[string]domain.WorkflowNode, len(r.WorkflowSnapshot.Nodes))
	for _, node := range r.WorkflowSnapshot.Nodes {
		nodes[node.ID] = node
	}
	firstAgent := ""
	for _, id := range paused {
		if !isScriptNode(nodes[id]) {
			firstAgent = id
			break
		}
	}
	note := ""
	if firstAgent != "" && strings.TrimSpace(humanContext) != "" {
		note = recordHumanContext(&r, firstAgent, "", humanContext)
	}
	for _, id := range paused {
		nr := r.Nodes[id]
		restoredFeedback := ""
		if nr.Status == "pending" && nr.Activity == "切回 SOP，等待继续" {
			restoredFeedback = nr.Feedback
		}
		nr.Status = "pending"
		nr.Error = ""
		nr.Activity = ""
		nr.FinishedAt = time.Time{}
		nr.Feedback = ""
		nr.ResumeSessionID = ""
		if !isScriptNode(nodes[id]) {
			nr.Feedback = strings.TrimSpace(restoredFeedback + "\n" + note)
			nr.ResumeSessionID = strings.TrimSpace(nr.SessionID)
			if nr.Guidance != "" {
				nr.Activity = guidanceRestartActivity
			}
		}
	}
	r.CancelRequested = false
	r.PauseRequested = false
	r.Status = "running"
	message := "人工确认直接继续运行"
	if note != "" {
		message = "人工补充信息后继续运行"
	}
	e.event(&r, paused[0], "run.resumed", message)
	appendControlTelemetry(&r, paused[0], "run.resumed", message)
	markRunRelationsRunning(e.repo, r)
	return e.persistControlDecision(runID, r, expected...)
}

// RefreshRunSOP replaces a stopped Run's frozen graph with the latest
// published SOP. Completed nodes with the same ID keep their outcomes, new
// nodes start pending, and the already materialised sandbox stays frozen.
func (e *Engine) RefreshRunSOP(runID string) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if r.Status == "running" || r.HasActiveNode() || (r.Status != "waiting" && !domain.TerminalRunStatus(r.Status)) {
		return fmt.Errorf("only a stopped run can update its SOP")
	}
	if e.executes() {
		var err error
		r, err = e.acquireLease(r)
		if err != nil {
			return err
		}
	}
	latest, ok := latestWorkflowDefinition(e.repo, r.WorkflowID)
	if !ok {
		return fmt.Errorf("workflow not found")
	}
	previousVersion, previousRevision := r.WorkflowSnapshot.Version, r.WorkflowSnapshot.Revision
	if previousVersion == latest.Version && previousRevision == latest.Revision {
		return nil
	}
	// A graph/role update must not silently replace the environment underneath
	// an existing workspace. A new Run will pick up the latest sandbox asset.
	latest.SandboxProfileID = r.WorkflowSnapshot.SandboxProfileID
	latest.SandboxSnapshot = r.WorkflowSnapshot.SandboxSnapshot
	var err error
	latest, err = latest.SelectNodes(r.WorkflowSnapshot.DisabledNodeIDs)
	if err != nil {
		return err
	}
	if r.ExecutionContext.LocalBranchDelivery {
		if !latest.SupportsLocalBranchDelivery() {
			return fmt.Errorf("新版 SOP 缺少本次本地分支交付所需的验收或交付节点")
		}
		latest = appendLocalBranchDelivery(latest)
	}
	latest, err = domain.AttachPreviewBuild(latest)
	if err != nil {
		return err
	}
	latest.VerifierSnapshots, err = e.repo.WorkflowVerifiers(latest, r.WorkflowSnapshot.VerifierSnapshots)
	if err != nil {
		return err
	}
	previousNodes := make(map[string]domain.WorkflowNode, len(r.WorkflowSnapshot.Nodes))
	for _, node := range r.WorkflowSnapshot.Nodes {
		previousNodes[node.ID] = node
	}
	for _, node := range latest.Nodes {
		if r.Nodes[node.ID] == nil {
			r.Nodes[node.ID] = &domain.NodeRun{NodeID: node.ID, Status: "pending"}
		} else if r.Nodes[node.ID].Status != "succeeded" && previousNodes[node.ID].ExecutorOverrideID != node.ExecutorOverrideID {
			clearNodeExecutorSession(r.Nodes[node.ID])
		}
	}
	r.WorkflowSnapshot = latest
	message := fmt.Sprintf("已更新为最新 SOP：v%d #%d → v%d #%d（保留当前运行环境）", previousVersion, previousRevision, latest.Version, latest.Revision)
	e.event(&r, "", "run.workflow_refreshed", message)
	appendControlTelemetry(&r, "", "run.workflow_refreshed", message)
	if err := e.repo.PutRun(r); err != nil {
		return err
	}
	e.publish(runID)
	return nil
}

func isUserPausedNode(nr *domain.NodeRun) bool {
	return nr != nil && nr.Status == "waiting_approval" && strings.Contains(nr.Activity, "用户暂停")
}

// resumeUnpausedGraph clears a pause that did not interrupt a node.
// A human gate still blocks: resume must not approve it. Otherwise a finished
// SOP goes back to the scheduler so it can settle, pending work continues,
// and an idle group returns to waiting for the next task.
func resumeUnpausedGraph(r *domain.Run) (bool, error) {
	if r == nil {
		return false, fmt.Errorf("run not found")
	}
	wf := r.WorkflowSnapshot
	if hasWaiting(wf, *r) {
		return false, nil
	}
	for _, n := range wf.Nodes {
		if r.Nodes[n.ID] == nil {
			return false, nil
		}
	}
	ready := readyNodes(wf, *r)
	r.CancelRequested = false
	r.PauseRequested = false
	if r.IsWorkspace() && len(ready) == 0 {
		r.Status = "waiting"
		return true, nil
	}
	if len(ready) > 0 || allSucceeded(wf, *r) || hasFailed(wf, *r) {
		r.Status = "running"
		return true, nil
	}
	return false, nil
}

func isScriptNode(node domain.WorkflowNode) bool {
	return node.Type == "script" || node.Type == "command"
}

func markRunRelationsRunning(st *repo.Store, r domain.Run) {
	if issueID := r.ExecutionContext.IssueID; issueID != "" {
		if issue, found := st.Issue(issueID); found && issue.Status != "done" && issue.Status != "closed" {
			issue.Status = "in_progress"
			issue.UpdatedAt = time.Now().UTC()
			_ = st.PutIssue(issue)
		}
	}
	if taskID := r.ExecutionContext.TaskID; taskID != "" {
		if task, found := st.Task(taskID); found {
			task.Status = "running"
			task.UpdatedAt = time.Now().UTC()
			_ = st.PutTask(task)
		}
	}
}

func (e *Engine) DeclineRetry(runID, nodeID string, expected ...NodeExpectation) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("run not found")
	}
	if err := checkNodeExpectation(r, expected); err != nil {
		return err
	}
	n := r.Nodes[nodeID]
	if n == nil || n.Status != "waiting_approval" {
		return fmt.Errorf("node is not waiting for approval")
	}
	n.Status = "failed"
	if strings.TrimSpace(n.Error) == "" {
		n.Error = "对话轮次用尽，人工选择不重试"
	}
	n.Activity = "人工选择不重试"
	n.FinishedAt = time.Now().UTC()
	e.event(&r, nodeID, "agent.turns.declined", "人工选择不重试本节点")
	appendControlTelemetry(&r, nodeID, "agent.turns.declined", "人工选择不重试本节点")
	r.Status = "failed"
	var err error
	if len(expected) > 0 {
		err = e.repo.PutRunAtRevision(r, r.Revision)
	} else {
		err = e.repo.PutRun(r)
	}
	if err != nil {
		return err
	}
	e.publish(runID)
	return nil
}

func overlayLatestNodeBindings(st *repo.Store, r *domain.Run, nodeIDs map[string]bool) {
	if st == nil || r == nil || len(nodeIDs) == 0 {
		return
	}
	latest, ok := latestWorkflowDefinition(st, r.WorkflowID)
	if !ok {
		return
	}
	byID := map[string]domain.WorkflowNode{}
	for _, n := range latest.Nodes {
		byID[n.ID] = n
	}
	for i := range r.WorkflowSnapshot.Nodes {
		n := &r.WorkflowSnapshot.Nodes[i]
		if !nodeIDs[n.ID] {
			continue
		}
		src, ok := byID[n.ID]
		if !ok {
			continue
		}
		if n.ExecutorOverrideID != src.ExecutorOverrideID {
			clearNodeExecutorSession(r.Nodes[n.ID])
		}
		n.AgentID, n.ExecutorID = src.AgentID, src.ExecutorID
		n.ExecutorOverrideID = src.ExecutorOverrideID
		n.ArtifactOutputs = src.ArtifactOutputs
		n.OnFailure, n.RejectTo = src.OnFailure, src.RejectTo
		n.RetryStrategy, n.CarryOver = src.RetryStrategy, src.CarryOver
		if src.MaxAttempts > n.MaxAttempts {
			n.MaxAttempts = src.MaxAttempts
		}
		if src.MaxReworks > n.MaxReworks {
			n.MaxReworks = src.MaxReworks
		}
	}
	if latest.Version > r.WorkflowSnapshot.Version {
		r.WorkflowSnapshot.Version = latest.Version
	}
}

func clearNodeExecutorSession(state *domain.NodeRun) {
	if state == nil {
		return
	}
	if continuingInterruptedAttempt(state) {
		state.Activity = ""
	}
	state.SessionID = ""
	state.ResumeSessionID = ""
	state.A2ATaskID = ""
}

func resumeNodeID(r domain.Run) string {
	wf := r.WorkflowSnapshot
	order := make([]string, 0, len(wf.Nodes))
	for _, n := range wf.Nodes {
		order = append(order, n.ID)
	}
	if len(order) == 0 {
		for id := range r.Nodes {
			order = append(order, id)
		}
	}
	for _, id := range order {
		if nr := r.Nodes[id]; nr != nil && (nr.Status == "cancelled" || nr.Status == "failed") {
			return id
		}
	}
	ready := readyNodes(wf, r)
	if len(ready) > 0 {
		return ready[0].ID
	}
	// 兜底：选第一个尚未成功的节点（例如取消/中断后仍停留在 running 的节点）。
	// 这样即便历史遗留的 run 节点状态未收敛，也能定位到续跑目标，避免返回空。
	for _, id := range order {
		if nr := r.Nodes[id]; nr != nil && nr.Status != "succeeded" {
			return id
		}
	}
	return ""
}
