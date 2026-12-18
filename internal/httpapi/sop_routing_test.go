package httpapi

import (
	"agentflow/internal/domain"
	"encoding/json"
	"testing"
	"time"
)

func TestDedicatedSOPRunners(t *testing.T) {
	f := cvBNewHTTPFixture(t)
	f.e.ConfigureExecution("test", "test", time.Minute, false)
	const provider = "terminal"
	for _, id := range []string{"mac-a", "mac-b"} {
		r := domain.Runner{ID: id, Name: id, OwnerUserID: f.user.ID, Status: domain.RunnerStatusOnline, RunnerVersion: "1.0.0", Runtimes: []domain.RunnerRuntime{{Provider: provider, Status: "ready"}}}
		if err := f.s.PutRunner(r); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate stale queued tasks created before enabling the policy.
	for _, id := range []string{"", "mac-b"} {
		if err := f.s.PutRunnerTask(domain.RunnerTask{ID: "legacy" + id, RunnerID: id, Provider: provider}); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AGENTFLOW_PRIMARY_RUNNER", "mac-a")
	t.Setenv("AGENTFLOW_EVAL_RUNNER", "mac-b")
	t.Setenv("AGENTFLOW_EVAL_WORKFLOWS", "evaluate, second")
	now := time.Now().UTC()
	claim := func(machine, want string) {
		t.Helper()
		providers := []string{provider}
		ok, err := f.s.RunnerTaskAvailable(machine, providers)
		if err != nil || ok != (want != "") {
			t.Fatalf("%s availability %v, %v want %q", machine, ok, err, want)
		}
		task, ok, err := f.s.ClaimRunnerTask(machine, providers, now, time.Minute)
		if err != nil || ok != (want != "") || task.ID != want {
			t.Fatalf("%s claimed %q %v, want %q", machine, task.ID, err, want)
		}
	}
	claim("mac-b", "")
	claim("mac-a", "")
	if err := f.s.PutRunnerTask(domain.RunnerTask{ID: "direct", RunnerID: "mac-b", Provider: provider}); err == nil {
		t.Fatal("B accepted direct work")
	}
	for _, tc := range []struct{ id, target, wrong string }{{"evaluate-copy", "mac-a", "mac-b"}, {"evaluate", "mac-b", "mac-a"}} {
		wf := domain.WorkflowDefinition{ID: tc.id, Name: tc.id, ProjectID: "platform", Status: "published", SandboxProfileID: "test-native", Nodes: []domain.WorkflowNode{{ID: "test", Name: "test", Type: "script", Script: "echo ok", ScriptLanguage: "shell"}}}
		if err := f.s.PutWorkflow(wf); err != nil {
			t.Fatal(err)
		}
		rec := cvBRequest(t, f, "GET", "/api/sop-launch/options?projectId=platform&workflowId="+tc.id, nil, true)
		var opts sopLaunchOptions
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &opts) != nil || len(opts.Runners) != 1 || opts.Runners[0].ID != tc.target || opts.DefaultRunner != tc.target || opts.Runners[0].Error != "" || opts.Cloud.Error == "" {
			t.Fatalf("launch: %d %s", rec.Code, rec.Body.String())
		}
		ec := domain.TelemetryContext{ProjectID: "platform", ResponsibleUserID: f.user.ID}
		for _, bad := range []domain.TelemetryContext{
			{ExecutionPinned: true, ExecutionRunnerID: tc.wrong, ResponsibleUserID: f.user.ID},
			{ExecutionMode: domain.ExecutionModeCloud, ExecutionPinned: true, ResponsibleUserID: f.user.ID},
			{ResponsibleUserID: f.user.ID + 1},
			{ParentRunID: "parent", ExecutionRunnerID: tc.wrong, ResponsibleUserID: f.user.ID},
		} {
			if _, err := f.e.StartSelectedSOP(wf, "input", nil, bad); err == nil {
				t.Fatalf("accepted wrong target for %s", tc.id)
			}
		}
		run, err := f.e.StartSelectedSOP(wf, "input", nil, ec)
		if err != nil || !run.ExecutionContext.ExecutionPinned || run.ExecutionContext.ExecutionRunnerID != tc.target {
			t.Fatalf("start %s: %v %s", tc.id, err, run.ExecutionContext.ExecutionRunnerID)
		}
		task := domain.RunnerTask{ID: "test-" + tc.id, RunID: run.ID, RunnerID: tc.wrong, Provider: provider, MaxAttempts: 2}
		if err := f.s.PutRunnerTask(task); err == nil {
			t.Fatal("accepted wrong target")
		}
		task.RunnerID = tc.target
		if err := f.s.PutRunnerTask(task); err != nil {
			t.Fatal(err)
		}
		claim(tc.wrong, "")
		claim(tc.target, task.ID)
		now = now.Add(2 * time.Minute)
		if recovered, err := f.s.ExpireRunnerTasks(now); err != nil || len(recovered) != 1 {
			t.Fatalf("expire: %v %d", err, len(recovered))
		}
		claim(tc.wrong, "")
		claim(tc.target, task.ID)
		complete := func() error {
			return f.s.CompleteRunnerTask(task.ID, tc.target, domain.RunnerTaskSuccess, nil, "ok", "", nil, nil, now)
		}
		if err := complete(); err != nil {
			t.Fatal(err)
		}
		if complete() == nil {
			t.Fatal("duplicate accepted")
		}
		runner, _ := f.s.Runner(tc.target)
		runner.Status = domain.RunnerStatusOffline
		if err := f.s.PutRunner(runner); err != nil {
			t.Fatal(err)
		}
		if _, err := f.e.StartSelectedSOP(wf, "input", nil, ec); err == nil {
			t.Fatal("offline fallback")
		}
	}
	t.Setenv("AGENTFLOW_PRIMARY_RUNNER", "mac-b")
	if _, err := f.e.StartWithExecutionContext("evaluate", "input", domain.RepositoryContext{}, domain.TelemetryContext{ResponsibleUserID: f.user.ID}); err == nil {
		t.Fatal("invalid policy accepted")
	}
}
