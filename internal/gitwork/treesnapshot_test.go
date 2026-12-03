package gitwork

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotWorktreeTreeAndDiffWithoutIndexSideEffects(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc Hello() string { return \"v1\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	runGit("commit", "-m", "initial")

	baseTree, err := ResolveBaseTree(ctx, dir, "")
	if err != nil {
		t.Fatal(err)
	}

	// Modify tracked file + add untracked file + add .env (must be excluded) + .agentflow (must be excluded).
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n\nfunc Hello() string { return \"v2\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package app\n\nconst Extra = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".agentflow"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agentflow", "state.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	round0Tree, err := SnapshotWorktreeTree(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if round0Tree == baseTree {
		t.Fatal("expected round0Tree to differ from baseTree")
	}

	// Ensure real git index was NOT staged by SnapshotWorktreeTree.
	staged, err := exec.CommandContext(ctx, "git", "-C", dir, "diff", "--cached", "--name-only").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(staged)) != "" {
		t.Fatalf("expected clean real git index, got staged files: %q", string(staged))
	}

	fullDiff, _, err := DiffTreeObjects(ctx, dir, baseTree, round0Tree, "sources/backend", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fullDiff, "b/sources/backend/app.go") || !strings.Contains(fullDiff, "b/sources/backend/extra.go") {
		t.Fatalf("unexpected fullDiff:\n%s", fullDiff)
	}
	if strings.Contains(fullDiff, ".env") || strings.Contains(fullDiff, ".agentflow") {
		t.Fatalf("sensitive or internal files leaked into snapshot diff:\n%s", fullDiff)
	}

	// Round 1 fix modifies extra.go only -> Interdiff shows ONLY extra.go!
	if err := os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package app\n\nconst Extra = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	round1Tree, err := SnapshotWorktreeTree(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	interdiff, _, err := DiffTreeObjects(ctx, dir, round0Tree, round1Tree, "sources/backend", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(interdiff, "extra.go") || strings.Contains(interdiff, "app.go") {
		t.Fatalf("expected interdiff to contain only extra.go:\n%s", interdiff)
	}

	// Simulate rogue mutations during a read-only turn: edit app.go, delete extra.go, create rogue/junk.txt, touch .agentflow/keep.txt.
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("corrupted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "extra.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "rogue"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rogue", "junk.txt"), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agentflow", "keep.txt"), []byte("gate"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RestoreWorktreeTree(ctx, dir, round1Tree); err != nil {
		t.Fatal(err)
	}
	restoredTree, err := SnapshotWorktreeTree(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if restoredTree != round1Tree {
		t.Fatalf("expected restoredTree %s to match round1Tree %s", restoredTree, round1Tree)
	}
	if _, err := os.Stat(filepath.Join(dir, "rogue", "junk.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected rogue/junk.txt to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".agentflow", "keep.txt")); err != nil {
		t.Fatalf("expected .agentflow/keep.txt to be preserved: %v", err)
	}
}

func TestEnsureWorkspaceGitBaselineSupportsGreenfieldWorkspace(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(dir, "index.ts"), []byte("export const ok = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureWorkspaceGitBaseline(ctx, dir); err != nil {
		t.Fatal(err)
	}
	base, err := ResolveBaseTree(ctx, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	head, err := SnapshotWorktreeTree(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	diff, _, err := DiffTreeObjects(ctx, dir, base, head, "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "+export const ok = true;") {
		t.Fatalf("expected greenfield diff to show index.ts:\n%s", diff)
	}
}
