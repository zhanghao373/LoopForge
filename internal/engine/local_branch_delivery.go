package engine

import (
	"context"
	"fmt"
	"slices"
	"time"

	"agentflow/internal/domain"
)

func appendLocalBranchDelivery(workflow domain.WorkflowDefinition) domain.WorkflowDefinition {
	node := domain.WorkflowNode{
		ID: domain.LocalBranchDeliveryNode, Name: "提交到本地开发分支",
		Type: domain.LocalBranchDeliveryNode, MetricStage: "none", MaxAttempts: 1,
	}
	workflow.Nodes = slices.Clone(workflow.Nodes)
	workflow.Edges = slices.Clone(workflow.Edges)
	hasSuccessor := make(map[string]bool, len(workflow.Edges))
	for _, edge := range workflow.Edges {
		hasSuccessor[edge.Source] = true
	}
	for _, previous := range workflow.Nodes {
		if !hasSuccessor[previous.ID] {
			workflow.Edges = append(workflow.Edges, domain.WorkflowEdge{
				ID: previous.ID + "-to-" + node.ID, Source: previous.ID, Target: node.ID, When: "success",
			})
		}
	}
	workflow.Nodes = append(workflow.Nodes, node)
	return workflow
}

func (e *Engine) executeLocalBranchDelivery(ctx context.Context, run domain.Run, node domain.WorkflowNode, attempt, generation int) error {
	approval := run.Nodes[domain.LocalBranchApprovalNode]
	if !run.ExecutionContext.LocalBranchDelivery || approval == nil || approval.Status != "succeeded" || run.ExecutionContext.ParentRunID != "" {
		return fmt.Errorf("本地分支需要本次运行的人工验收通过")
	}
	runnerID := e.defaultExecutionRunner(run)
	runner, ok := e.repo.Runner(runnerID)
	if !ok || runner.OwnerUserID != run.ExecutionContext.ResponsibleUserID || !runner.SupportsLocalBranchDelivery() ||
		run.ExecutionContext.LocalSourcesIsolated && !runner.SupportsIsolatedLocalSources() {
		return fmt.Errorf("本地分支需要本人已升级的执行机器")
	}
	invocation := &domain.RunnerInvocation{RunID: run.ID, NodeID: node.ID}
	bindRunnerRepositories(invocation, run, "", "", "")
	task := domain.RunnerTask{
		ID:       fmt.Sprintf("rt-%d-%s", time.Now().UnixNano(), node.ID),
		RunnerID: runnerID, Provider: "terminal", Action: domain.RunnerTaskActionLocalBranch,
		RunID: run.ID, NodeID: node.ID, Workspace: runnerWorkspaceRel(run, node.ID),
		Status: domain.RunnerTaskQueued, MaxAttempts: 1, Invocation: invocation,
	}
	if err := e.repo.PutRunnerTask(task); err != nil {
		return err
	}
	e.notifyRunnerDispatch("terminal")
	final, err := e.awaitRunnerTask(ctx, task.ID, nil)
	if err != nil {
		return err
	}
	if final.Status != domain.RunnerTaskSuccess {
		return fmt.Errorf("本地分支提交失败：%s", final.Error)
	}
	e.updateRun(run.ID, func(current *domain.Run) {
		nr := current.Nodes[node.ID]
		if !shouldCommitNodeOutcome(*current, nr, generation, attempt, true) {
			return
		}
		nr.Status = "succeeded"
		nr.FinishedAt = time.Now().UTC()
		nr.Output = final.Result
		nr.Error = ""
		appendArtifact(current, node.ID, attempt, "local-branches", "local-branches.txt", "text/plain", []byte(final.Result))
		e.event(current, node.ID, "node.succeeded", "已提交到本地开发分支")
	})
	return nil
}
