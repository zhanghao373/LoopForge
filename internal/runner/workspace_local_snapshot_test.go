package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestRunnerLocalSnapshotGroupsParallelSourceChanges(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "runs", "parallel-dev", "workspace")
	back := "sources/backend"
	front := "sources/backend_web"
	for _, dir := range []string{back, front} {
		if err := os.MkdirAll(filepath.Join(workspace, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", workspace}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "--template=", "-b", "agentflow-base")
	git("config", "user.email", "runner@example.com")
	git("config", "user.name", "Runner")
	git("config", "commit.gpgsign", "false")
	write(back+"/app.txt", "backend start\n")
	write(back+"/removed.txt", "old file\n")
	write(front+"/app.txt", "frontend start\n")
	git("add", ".")
	git("commit", "-qm", "LoopForge local source")
	baseline := git("rev-parse", "HEAD")

	// One node has already committed a change. Both nodes keep modifying
	// their copies while the IDE reads the common workspace.
	write(back+"/app.txt", "backend changed\n")
	git("add", "--", back+"/app.txt")
	git("commit", "-qm", "backend work")
	writes := make(chan error, 2)
	go func() {
		writes <- os.Remove(filepath.Join(workspace, back, "removed.txt"))
	}()
	go func() {
		writes <- os.WriteFile(filepath.Join(workspace, front, "app.txt"), []byte("frontend changed\n"), 0o600)
	}()
	for range 2 {
		if err := <-writes; err != nil {
			t.Fatal(err)
		}
	}
	write("review.md", "report\n")
	for _, dir := range []string{".pnpm-store", front + "/.next", back + "/.venv"} {
		if err := os.MkdirAll(filepath.Join(workspace, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		write(dir+"/generated.txt", "tool cache\n")
	}
	write(".git/index.lock", "")
	t.Cleanup(func() { _ = os.Remove(filepath.Join(workspace, ".git", "index.lock")) })

	d := &Daemon{cfg: Config{DefaultWorkspaceRoot: root}}
	request := domain.RunnerWorkspaceRequest{
		RunID: "parallel-dev", RunStatus: "running", WorkspaceLayout: domain.RunnerWorkspaceLayoutShared,
		LocalSourceDirectories: []string{back, front},
	}
	check := func(result any) {
		t.Helper()
		response := d.readRunnerWorkspace(context.Background(), request)
		if response.Error != "" {
			t.Fatal(response.Error)
		}
		if err := json.Unmarshal(response.Payload, result); err != nil {
			t.Fatal(err)
		}
	}
	request.Operation = domain.RunnerWorkspaceOperationTree
	var tree struct {
		Entries []runnerWorkspaceEntry
	}
	check(&tree)
	for _, entry := range tree.Entries {
		if strings.HasSuffix(entry.Path, "/generated.txt") {
			t.Errorf("tool cache included in workspace tree: %s", entry.Path)
		}
	}
	for _, stamp := range []string{"", baseline + "\n"} {
		write(".git/"+localSourceStamp, stamp)
		request.Operation = domain.RunnerWorkspaceOperationInfo
		var info struct {
			LocalSnapshot bool                    `json:"localSnapshot"`
			Repositories  []string                `json:"repositories"`
			Changes       []runnerWorkspaceChange `json:"changes"`
			Warning       string                  `json:"warning"`
		}
		check(&info)
		if !info.LocalSnapshot || info.Warning != "" || !slices.Equal(info.Repositories, []string{back, front, "workspace"}) || len(info.Changes) != 4 {
			t.Fatalf("unexpected workspace status: %+v", info)
		}
		want := map[string]string{"review.md": "workspace", back + "/app.txt": back, back + "/removed.txt": back, front + "/app.txt": front}
		for _, change := range info.Changes {
			if want[change.Path] != change.Repository {
				t.Errorf("wrong source for %+v", change)
			}
			delete(want, change.Path)
		}
		if len(want) != 0 {
			t.Fatalf("missing changes: %v", want)
		}

		request.Operation = domain.RunnerWorkspaceOperationDiff
		for _, test := range []struct{ path, original, modified, other string }{
			{back + "/app.txt", "backend start\n", "backend changed\n", front},
			{front + "/app.txt", "frontend start\n", "frontend changed\n", back + "/"},
			{back + "/removed.txt", "old file\n", "", front},
		} {
			request.Path = test.path
			var comparison struct{ Original, Modified, Diff string }
			check(&comparison)
			if comparison.Original != test.original || comparison.Modified != test.modified || comparison.Diff == "" || strings.Contains(comparison.Diff, test.other) {
				t.Errorf("%s: unexpected diff %+v", test.path, comparison)
			}
		}
	}
}
