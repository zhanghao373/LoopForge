package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestLocalBranchDeliveryKeepsSourceCheckoutsAndIsIdempotent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var paths []string
	for _, name := range []string{"backend", "frontend"} {
		source := filepath.Join(root, name)
		if err := os.Mkdir(source, 0o700); err != nil {
			t.Fatal(err)
		}
		runGitT(t, source, "init", "-qb", "develop")
		write(filepath.Join(source, "app.txt"), "baseline\n")
		write(filepath.Join(source, "remove.txt"), "delete me\n")
		runGitT(t, source, "add", ".")
		runGitT(t, source, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "baseline")
		paths = append(paths, source)
	}
	daemon := Daemon{cfg: Config{LocalSourceRoots: []string{root}, DefaultWorkspaceRoot: filepath.Join(root, "workspaces")}}
	makeRun := func(id string) (domain.RunnerTask, string) {
		t.Helper()
		inv := &domain.RunnerInvocation{RunID: id, LocalSourcePaths: paths, LocalBranchDelivery: true}
		workspace := filepath.Join(daemon.cfg.DefaultWorkspaceRoot, "runs", id, "workspace")
		if err := daemon.checkoutInvocationWorkspace(context.Background(), workspace, inv); err != nil {
			t.Fatal(err)
		}
		for _, dir := range inv.SourceDirectories() {
			write(filepath.Join(workspace, dir, "app.txt"), "from SOP\n")
			write(filepath.Join(workspace, dir, "new.bin"), "binary\x00change")
			if err := os.Remove(filepath.Join(workspace, dir, "remove.txt")); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(workspace, "delivery.md"), "report outside source trees")
		return domain.RunnerTask{RunID: id, Invocation: inv}, "codex/sop-" + id
	}

	blocked, blockedBranch := makeRun("run-blocked")
	runGitT(t, paths[1], "branch", blockedBranch)
	if _, err := daemon.deliverLocalBranches(context.Background(), blocked); err == nil {
		t.Fatal("an existing unrelated branch was overwritten")
	}
	if got := runGitT(t, paths[0], "branch", "--list", blockedBranch); got != "" {
		t.Fatalf("backend branch published before frontend validation: %q", got)
	}

	task, branch := makeRun("run-delivery")
	write(filepath.Join(paths[0], "app.txt"), "user worktree edit\n")
	runGitT(t, paths[0], "add", "app.txt")
	report, err := daemon.deliverLocalBranches(context.Background(), task)
	if err != nil || !strings.Contains(report, branch) {
		t.Fatalf("delivery = %q, %v", report, err)
	}
	for _, source := range paths {
		if got := runGitT(t, source, "branch", "--show-current"); got != "develop" {
			t.Fatalf("checked-out branch = %q", got)
		}
		if got := runGitT(t, source, "show", branch+":app.txt"); got != "from SOP" {
			t.Fatalf("delivered file = %q", got)
		}
		if got := runGitT(t, source, "show", branch+":new.bin"); got != "binary\x00change" {
			t.Fatalf("delivered binary = %q", got)
		}
		if got := runGitT(t, source, "ls-tree", "--name-only", branch); got != "app.txt\nnew.bin" {
			t.Fatalf("unexpected files on delivery branch: %q", got)
		}
		if got := runGitT(t, source, "rev-parse", branch+"^"); got != runGitT(t, source, "rev-parse", "HEAD") {
			t.Fatalf("delivery is not based on original HEAD: %s", got)
		}
	}
	if got := runGitT(t, paths[0], "show", ":app.txt"); got != "user worktree edit" {
		t.Fatalf("source index was changed: %q", got)
	}
	if repeated, err := daemon.deliverLocalBranches(context.Background(), task); err != nil || repeated != report {
		t.Fatalf("repeated delivery = %q, %v", repeated, err)
	}
}

func TestIsolatedLocalSourcesRunAndDeliverIndependently(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(file, content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{filepath.Join(root, "api"), filepath.Join(root, "web")}
	for index, path := range paths {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		runGitT(t, path, "init", "-qb", "develop")
		write(filepath.Join(path, "app.txt"), []string{"backend original\n", "frontend original\n"}[index])
		runGitT(t, path, "add", ".")
		runGitT(t, path, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "baseline")
	}
	reference := filepath.Join(root, "design notes")
	if err := os.Mkdir(reference, 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(reference, "design.md"), "reference for integration")
	daemon := Daemon{cfg: Config{LocalSourceRoots: []string{root}, DefaultWorkspaceRoot: filepath.Join(root, "workspaces")}}
	inv := domain.RunnerInvocation{
		RunID: "run-isolated", LocalSourcePaths: []string{paths[0], paths[1], reference}, LocalBranchDelivery: true, LocalSourcesIsolated: true,
		GitUserName: "Runner Test", GitUserEmail: "runner@example.test",
	}
	dirs := inv.SourceDirectories()
	inv.LocalDeliveryDirectories = dirs[:2]
	workspace := filepath.Join(daemon.cfg.DefaultWorkspaceRoot, "runs", inv.RunID, "workspace")
	if err := daemon.checkoutInvocationWorkspace(ctx, workspace, &inv); err != nil {
		t.Fatal(err)
	}
	back, front := inv, inv
	back.LocalSourceDirectory, front.LocalSourceDirectory = dirs[0], dirs[1]
	backend, err := localSourceExecutionDirectory(workspace, &back)
	if err != nil {
		t.Fatal(err)
	}
	frontend, err := localSourceExecutionDirectory(workspace, &front)
	if err != nil {
		t.Fatal(err)
	}
	if qa, err := localSourceExecutionDirectory(workspace, &inv); err != nil || qa != workspace {
		t.Fatalf("QA directory = %q, %v", qa, err)
	}
	if err := os.Mkdir(filepath.Join(workspace, ".agentflow"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(workspace, ".agentflow", "contract.md"), "shared contract")
	content, err := os.ReadFile(filepath.Join(backend, ".agentflow", "contract.md"))
	if err != nil || string(content) != "shared contract" {
		t.Fatalf("scoped node could not read its inputs: %q, %v", content, err)
	}
	frontHead := runGitT(t, frontend, "rev-parse", "HEAD")
	write(filepath.Join(backend, "app.txt"), "backend update\n")
	write(filepath.Join(frontend, "app.txt"), "frontend update\n")
	cmds := make([]*exec.Cmd, 2)
	for index, dir := range []string{backend, frontend} {
		cmd := exec.Command("git", "add", "-A")
		cmd.Dir = dir
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds[index] = cmd
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	runGitT(t, backend, "switch", "-c", "backend-work")
	runGitT(t, backend, "commit", "-qm", "scoped backend")
	if got := runGitT(t, frontend, "rev-parse", "HEAD"); got != frontHead {
		t.Fatalf("frontend HEAD changed to %s", got)
	}
	if got := runGitT(t, frontend, "diff", "--cached", "--name-only"); got != "app.txt" {
		t.Fatalf("frontend index = %q", got)
	}
	docsCopy := filepath.Join(workspace, dirs[2], "design.md")
	if data, err := os.ReadFile(docsCopy); err != nil || string(data) != "reference for integration" {
		t.Fatalf("QA cannot read the reference directory: %q, %v", data, err)
	}
	write(docsCopy, "edited in the task")
	write(filepath.Join(workspace, "delivery.md"), "QA report")
	runGitT(t, workspace, "add", "-A")
	if got := runGitT(t, workspace, "diff", "--cached", "--name-only"); got != "delivery.md" {
		t.Fatalf("workspace root must stage only the shared report: %q", got)
	}

	request := domain.RunnerWorkspaceRequest{
		RunID: inv.RunID, RunStatus: "running", WorkspaceLayout: domain.RunnerWorkspaceLayoutShared, LocalSourceDirectories: dirs,
		Operation: domain.RunnerWorkspaceOperationDiff,
	}
	for index, dir := range dirs[:2] {
		request.Path = dir + "/app.txt"
		response := daemon.readRunnerWorkspace(ctx, request)
		var diff struct{ Diff, Original, Modified string }
		if response.Error != "" || json.Unmarshal(response.Payload, &diff) != nil {
			t.Fatalf("scoped diff response: %+v", response)
		}
		label := []string{"backend", "frontend"}[index]
		if diff.Original != label+" original\n" || diff.Modified != label+" update\n" || !strings.Contains(diff.Diff, dir+"/app.txt") {
			t.Fatalf("incorrect diff for %s: %+v", request.Path, diff)
		}
	}
	report, err := daemon.deliverLocalBranches(ctx, domain.RunnerTask{RunID: inv.RunID, Invocation: &inv})
	branch := "codex/sop-" + inv.RunID
	if err != nil || !strings.Contains(report, branch) {
		t.Fatalf("delivery = %q, %v", report, err)
	}
	if data, err := os.ReadFile(filepath.Join(reference, "design.md")); err != nil || string(data) != "reference for integration" {
		t.Fatalf("reference directory was changed by branch delivery: %q, %v", data, err)
	}
	for index, path := range paths {
		if got := runGitT(t, path, "show", branch+":app.txt"); got != []string{"backend update", "frontend update"}[index] {
			t.Fatalf("wrong delivery for %s: %q", path, got)
		}
		if got := runGitT(t, path, "ls-tree", "--name-only", branch); got != "app.txt" {
			t.Fatalf("unexpected path in delivered branch: %q", got)
		}
		if got := runGitT(t, path, "status", "--porcelain"); got != "" {
			t.Fatalf("original checkout is dirty: %q", got)
		}
	}
}
