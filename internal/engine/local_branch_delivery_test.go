package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
)

func TestLocalBranchDeliveryRunsAfterAcceptanceAndDelivery(t *testing.T) {
	workflow := domain.WorkflowDefinition{
		ID: "local-branch-test", Name: "Local branch", SandboxProfileID: "test-native",
		Nodes: []domain.WorkflowNode{
			{ID: "accept", Name: "Acceptance", Type: "approval", MaxAttempts: 1},
			{ID: "delivery", Name: "Delivery", Type: "approval", MaxAttempts: 1},
		},
		Edges: []domain.WorkflowEdge{edge("accept", "delivery")},
	}
	worker, store := parallelTestEngine(t, workflow)
	worker.WorkspaceCheckpointTransport = func(_ context.Context, _ domain.Run, _ domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
		return domain.RunnerWorkspaceResponse{Status: 404}, nil
	}
	runner := domain.Runner{
		ID: "local-delivery-runner", Name: "Mac", OwnerUserID: 1, Status: domain.RunnerStatusOnline,
		RunnerVersion: domain.RunnerVersionLocalBranchDelivery,
	}
	if err := store.PutRunner(runner); err != nil {
		t.Fatal(err)
	}
	run, err := worker.StartSelectedSOP(workflow, "deliver code", nil, domain.TelemetryContext{
		ExecutionPinned: true, ExecutionRunnerID: runner.ID, ResponsibleUserID: runner.OwnerUserID,
		LocalSourcePath: "/selected/source", LocalBranchDelivery: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Cancel(run.ID) })
	for _, id := range []string{"accept", "delivery"} {
		waitRun(t, store, run.ID, 5*time.Second, func(current domain.Run) bool {
			return current.Nodes[id].Status == "waiting_approval"
		})
		if len(store.RunnerTasks()) != 0 {
			t.Fatalf("branch delivery was queued before approving %s", id)
		}
		if err := worker.Approve(run.ID, id, "approved"); err != nil {
			t.Fatal(err)
		}
	}
	var task domain.RunnerTask
	waitRun(t, store, run.ID, 5*time.Second, func(current domain.Run) bool {
		for _, item := range store.RunnerTasks() {
			if item.Action == domain.RunnerTaskActionLocalBranch && item.RunID == run.ID {
				task = item
				return true
			}
		}
		return false
	})
	leased, ok, err := store.ClaimRunnerTask(runner.ID, []string{"terminal"}, time.Now().UTC(), time.Minute)
	if err != nil || !ok || leased.ID != task.ID || task.Invocation == nil || !task.Invocation.LocalBranchDelivery {
		t.Fatalf("claim = %s %v %v", leased.ID, ok, err)
	}
	if err := store.StartRunnerTask(task.ID, runner.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	report := "本地分支：codex/sop-" + run.ID
	if err := store.CompleteRunnerTask(task.ID, runner.ID, domain.RunnerTaskSuccess, nil, report, "", nil, nil, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	worker.NotifyRunnerTaskChanged(task.ID)
	done := waitRun(t, store, run.ID, 5*time.Second, func(current domain.Run) bool { return current.Status == "succeeded" })
	if !strings.Contains(done.Nodes[domain.LocalBranchDeliveryNode].Output, report) {
		t.Fatal("run did not persist the branch receipt")
	}
}
