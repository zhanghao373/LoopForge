package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestRunnerWorkspaceSnapshotTreesAndInterdiffWithoutIndexMutation(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "runs", "run-cr-trees", "workspace")
	backendDir := filepath.Join(workspace, "backend")
	if err := os.MkdirAll(backendDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", backendDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.name", "Runner Test")
	git("config", "user.email", "runner@example.com")
	if err := os.WriteFile(filepath.Join(backendDir, "handler.go"), []byte("package backend\n\nfunc Version() string { return \"v0\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "handler.go")
	git("commit", "-qm", "base")

	indexBefore, err := os.ReadFile(filepath.Join(backendDir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}

	// Round 0: uncommitted initial code + untracked file.
	if err := os.WriteFile(filepath.Join(backendDir, "handler.go"), []byte("package backend\n\nfunc Version() string { return \"v1-buggy\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backendDir, "helper.go"), []byte("package backend\n\nfunc Helper() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := &Daemon{cfg: Config{DefaultWorkspaceRoot: root}}
	repos := []domain.RepositoryContext{{RepositoryID: "repo-be", WorkspaceDir: "backend"}}

	snap0Resp := d.readRunnerWorkspace(context.Background(), domain.RunnerWorkspaceRequest{
		RunID:           "run-cr-trees",
		RunStatus:       "waiting",
		WorkspaceLayout: domain.RunnerWorkspaceLayoutShared,
		Repositories:    repos,
		Operation:       domain.RunnerWorkspaceOperationSnapshotTrees,
	})
	if snap0Resp.Status != 200 {
		t.Fatalf("snap0 status=%d err=%s", snap0Resp.Status, snap0Resp.Error)
	}
	var snap0 struct {
		BaseTrees map[string]string `json:"baseTrees"`
		Trees     map[string]string `json:"trees"`
	}
	if err := json.Unmarshal(snap0Resp.Payload, &snap0); err != nil {
		t.Fatal(err)
	}
	if snap0.BaseTrees["backend"] == "" || snap0.Trees["backend"] == "" || snap0.BaseTrees["backend"] == snap0.Trees["backend"] {
		t.Fatalf("unexpected snap0: %+v", snap0)
	}

	indexAfterSnap0, err := os.ReadFile(filepath.Join(backendDir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexBefore, indexAfterSnap0) {
		t.Fatal("snapshot_trees mutated real .git/index")
	}

	// Round 1 fix: modify handler.go.
	if err := os.WriteFile(filepath.Join(backendDir, "handler.go"), []byte("package backend\n\nfunc Version() string { return \"v2-fixed\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap1Resp := d.readRunnerWorkspace(context.Background(), domain.RunnerWorkspaceRequest{
		RunID:           "run-cr-trees",
		RunStatus:       "waiting",
		WorkspaceLayout: domain.RunnerWorkspaceLayoutShared,
		Repositories:    repos,
		Operation:       domain.RunnerWorkspaceOperationSnapshotTrees,
	})
	if snap1Resp.Status != 200 {
		t.Fatalf("snap1 status=%d err=%s", snap1Resp.Status, snap1Resp.Error)
	}
	var snap1 struct {
		Trees map[string]string `json:"trees"`
	}
	if err := json.Unmarshal(snap1Resp.Payload, &snap1); err != nil {
		t.Fatal(err)
	}

	interdiffResp := d.readRunnerWorkspace(context.Background(), domain.RunnerWorkspaceRequest{
		RunID:           "run-cr-trees",
		RunStatus:       "waiting",
		WorkspaceLayout: domain.RunnerWorkspaceLayoutShared,
		Repositories:    repos,
		Operation:       domain.RunnerWorkspaceOperationTreeDiff,
		BeforeTrees:     snap0.Trees,
		AfterTrees:      snap1.Trees,
	})
	if interdiffResp.Status != 200 {
		t.Fatalf("interdiff status=%d err=%s", interdiffResp.Status, interdiffResp.Error)
	}
	var diffPayload struct {
		Diff string `json:"diff"`
	}
	if err := json.Unmarshal(interdiffResp.Payload, &diffPayload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diffPayload.Diff, "-func Version() string { return \"v1-buggy\" }") ||
		!strings.Contains(diffPayload.Diff, "+func Version() string { return \"v2-fixed\" }") {
		t.Fatalf("unexpected interdiff:\n%s", diffPayload.Diff)
	}
	if strings.Contains(diffPayload.Diff, "helper.go") {
		t.Fatalf("interdiff should only include Round 1 delta, got:\n%s", diffPayload.Diff)
	}
}
