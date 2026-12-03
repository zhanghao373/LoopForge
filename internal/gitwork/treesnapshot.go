package gitwork

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func ValidTreeOrCommitHash(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

func sensitiveSnapshotPath(rel string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/")
	for _, part := range parts {
		switch part {
		case ".git", ".agentflow", ".ssh", ".gnupg", ".netrc", ".npmrc", "id_rsa", "id_ed25519":
			return true
		}
		if part == ".env" || strings.HasPrefix(part, ".env.") && !strings.HasSuffix(part, ".example") {
			return true
		}
	}
	return false
}

func safeTreeGitArgs(repoDir string, tail ...string) []string {
	args := []string{"-c", "safe.directory=*", "-c", "core.sharedRepository=0666", "--no-optional-locks", "-C", repoDir}
	return append(args, tail...)
}

// EnsureWorkspaceGitBaseline initializes a local baseline Git repository with
// an empty root commit when a repo-less cloud/local workspace has no .git yet,
// enabling tree snapshots and PR-style diffs on greenfield workspaces.
func EnsureWorkspaceGitBaseline(ctx context.Context, root string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(filepath.Join(absRoot, ".git")); statErr == nil {
		return nil
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	env := WithEnvValue(Env(""), "GIT_CEILING_DIRECTORIES", filepath.Dir(absRoot))
	env = WithEnvValue(env, "GIT_AUTHOR_NAME", "LoopForge")
	env = WithEnvValue(env, "GIT_AUTHOR_EMAIL", "workspace@users.noreply.loopforge.invalid")
	env = WithEnvValue(env, "GIT_COMMITTER_NAME", "LoopForge")
	env = WithEnvValue(env, "GIT_COMMITTER_EMAIL", "workspace@users.noreply.loopforge.invalid")

	initCmd := exec.CommandContext(ctx, "git", "-c", "safe.directory=*", "-c", "core.sharedRepository=0666", "init", "-q", absRoot)
	initCmd.Env = env
	if out, err := initCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git init baseline: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	excludePath := filepath.Join(absRoot, ".git", "info", "exclude")
	_ = os.MkdirAll(filepath.Dir(excludePath), 0o755)
	_ = os.WriteFile(excludePath, []byte(".agentflow/\nnode_modules/\n"), 0o644)
	commitCmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(absRoot, "commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "workspace baseline")...)
	commitCmd.Env = env
	if out, err := commitCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git baseline commit: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// HeadOrBaseTree returns the commit/tree SHA of HEAD (or an explicit base SHA)
// without modifying the repository.
func ResolveBaseTree(ctx context.Context, repoDir, explicitBase string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ref := "HEAD"
	if strings.TrimSpace(explicitBase) != "" {
		if !ValidTreeOrCommitHash(explicitBase) {
			return "", fmt.Errorf("invalid base ref")
		}
		ref = strings.TrimSpace(explicitBase)
	}
	cmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(repoDir, "rev-parse", "--verify", ref+"^{tree}")...)
	cmd.Env = WithEnvValue(Env(""), "GIT_CEILING_DIRECTORIES", filepath.Dir(repoDir))
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(out))
	if !ValidTreeOrCommitHash(tree) {
		return "", fmt.Errorf("unexpected git tree hash")
	}
	return tree, nil
}

// SnapshotWorktreeTree writes the repository's current working tree (including
// unstaged modifications and untracked files, while excluding .agentflow,
// tool caches and sensitive .env files) as an immutable Git tree object using
// a throwaway GIT_INDEX_FILE. Neither HEAD nor .git/index is modified.
func SnapshotWorktreeTree(ctx context.Context, repoDir string) (string, error) {
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return "", err
	}
	ceiling := filepath.Dir(absRepo)

	idxPathCmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(absRepo, "rev-parse", "--git-path", "index")...)
	idxPathCmd.Env = WithEnvValue(Env(""), "GIT_CEILING_DIRECTORIES", ceiling)
	idxRaw, err := idxPathCmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve git index: %w", err)
	}
	srcIndex := strings.TrimSpace(string(idxRaw))
	if !filepath.IsAbs(srcIndex) {
		srcIndex = filepath.Join(absRepo, srcIndex)
	}

	tmpFile, err := os.CreateTemp("", "agentflow-tree-idx-*")
	if err != nil {
		return "", err
	}
	tmpIndex := tmpFile.Name()
	defer os.Remove(tmpIndex)

	if src, openErr := os.Open(srcIndex); openErr == nil {
		_, copyErr := io.Copy(tmpFile, src)
		_ = src.Close()
		_ = tmpFile.Close()
		if copyErr != nil {
			return "", copyErr
		}
	} else {
		_ = tmpFile.Close()
		// Git expects a non-existent GIT_INDEX_FILE rather than a 0-byte file
		// when bootstrapping an empty index.
		_ = os.Remove(tmpIndex)
	}

	gitEnv := WithEnvValue(WithEnvValue(Env(""), "GIT_CEILING_DIRECTORIES", ceiling), "GIT_INDEX_FILE", tmpIndex)
	addArgs := safeTreeGitArgs(
		absRepo, "add", "-A", "--", ".",
		":(exclude).agentflow",
		":(exclude,glob)**/.agentflow/**",
		":(exclude,glob)**/node_modules/**",
		":(exclude,glob)**/.pnpm-store/**",
		":(exclude,glob)**/.next/**",
		":(exclude,glob)**/.venv/**",
		":(exclude,glob)**/.cache/**",
	)
	addCmd := exec.CommandContext(ctx, "git", addArgs...)
	addCmd.Env = gitEnv
	if out, addErr := addCmd.CombinedOutput(); addErr != nil {
		return "", fmt.Errorf("stage temp tree: %w (%s)", addErr, strings.TrimSpace(string(out)))
	}

	lsCmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(absRepo, "ls-files", "-z")...)
	lsCmd.Env = gitEnv
	if listed, lsErr := lsCmd.Output(); lsErr == nil && len(listed) > 0 {
		var drop []string
		for _, raw := range bytes.Split(listed, []byte{0}) {
			p := string(raw)
			if p != "" && sensitiveSnapshotPath(p) {
				drop = append(drop, p)
			}
		}
		if len(drop) > 0 {
			rmArgs := safeTreeGitArgs(absRepo, append([]string{"rm", "--cached", "-q", "--ignore-unmatch", "--"}, drop...)...)
			rmCmd := exec.CommandContext(ctx, "git", rmArgs...)
			rmCmd.Env = gitEnv
			_ = rmCmd.Run()
		}
	}

	writeCmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(absRepo, "write-tree")...)
	writeCmd.Env = gitEnv
	treeOut, err := writeCmd.Output()
	if err != nil {
		return "", fmt.Errorf("git write-tree: %w", err)
	}
	tree := strings.TrimSpace(string(treeOut))
	if !ValidTreeOrCommitHash(tree) {
		return "", fmt.Errorf("invalid tree hash from write-tree")
	}
	return tree, nil
}

// RestoreWorktreeTree reverts any unintended file modifications, deletions or
// newly created untracked files introduced during a read-only review turn back
// to targetTree, without touching HEAD, .git/index, or .agentflow state.
func RestoreWorktreeTree(ctx context.Context, repoDir, targetTree string) error {
	targetTree = strings.TrimSpace(targetTree)
	if !ValidTreeOrCommitHash(targetTree) {
		return nil
	}
	afterTree, err := SnapshotWorktreeTree(ctx, repoDir)
	if err != nil || afterTree == targetTree {
		return err
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	gitEnv := WithEnvValue(Env(""), "GIT_CEILING_DIRECTORIES", filepath.Dir(absRepo))

	diffCmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(absRepo, "diff", "--name-status", "--no-renames", "-z", targetTree, afterTree)...)
	diffCmd.Env = gitEnv
	diffOut, err := diffCmd.Output()
	if err != nil {
		return fmt.Errorf("diff trees for restore: %w", err)
	}
	tokens := bytes.Split(diffOut, []byte{0})
	for i := 0; i+1 < len(tokens); i += 2 {
		status := strings.TrimSpace(string(tokens[i]))
		rel := filepath.ToSlash(string(tokens[i+1]))
		if status == "" || rel == "" || sensitiveSnapshotPath(rel) {
			continue
		}
		cleanRel := filepath.Clean(filepath.FromSlash(rel))
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
			continue
		}
		dest := filepath.Join(absRepo, cleanRel)
		if status == "A" {
			_ = os.RemoveAll(dest)
			for parent := filepath.Dir(dest); parent != absRepo && strings.HasPrefix(parent, absRepo+string(filepath.Separator)); parent = filepath.Dir(parent) {
				if rmErr := os.Remove(parent); rmErr != nil {
					break
				}
			}
			continue
		}
		lsCmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(absRepo, "ls-tree", "-z", targetTree, "--", rel)...)
		lsCmd.Env = gitEnv
		lsOut, lsErr := lsCmd.Output()
		if lsErr != nil || len(lsOut) == 0 {
			continue
		}
		meta, _, _ := strings.Cut(string(bytes.TrimRight(lsOut, "\x00")), "\t")
		fields := strings.Fields(meta)
		modeStr := ""
		if len(fields) > 0 {
			modeStr = fields[0]
		}
		blobCmd := exec.CommandContext(ctx, "git", safeTreeGitArgs(absRepo, "cat-file", "blob", targetTree+":"+rel)...)
		blobCmd.Env = gitEnv
		content, blobErr := blobCmd.Output()
		if blobErr != nil {
			continue
		}
		_ = os.RemoveAll(dest)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			continue
		}
		if modeStr == "120000" {
			_ = os.Symlink(string(content), dest)
			continue
		}
		perm := os.FileMode(0o644)
		if modeStr == "100755" {
			perm = 0o755
		}
		_ = os.WriteFile(dest, content, perm)
	}
	return nil
}

// DiffTreeObjects returns a unified diff between two tree/commit hashes inside
// repoDir, optionally scoped to relPath and prefixed with label (e.g. sources/api).
func DiffTreeObjects(ctx context.Context, repoDir, beforeTree, afterTree, label, relPath string, limit int) (string, bool, error) {
	if !ValidTreeOrCommitHash(beforeTree) || !ValidTreeOrCommitHash(afterTree) {
		return "", false, fmt.Errorf("invalid tree hash for diff")
	}
	if limit <= 0 {
		limit = 1024 * 1024
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return "", false, err
	}
	args := safeTreeGitArgs(absRepo, "--literal-pathspecs", "diff", "--no-ext-diff", "--no-color")
	cleanLabel := strings.Trim(filepath.ToSlash(strings.TrimSpace(label)), "/")
	if cleanLabel != "" && cleanLabel != "." && cleanLabel != "workspace" {
		args = append(args, "--src-prefix=a/"+cleanLabel+"/", "--dst-prefix=b/"+cleanLabel+"/")
	}
	args = append(args, strings.TrimSpace(beforeTree), strings.TrimSpace(afterTree), "--")
	if strings.TrimSpace(relPath) != "" {
		args = append(args, filepath.FromSlash(strings.TrimSpace(relPath)))
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = WithEnvValue(Env(""), "GIT_CEILING_DIRECTORIES", filepath.Dir(absRepo))
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", false, fmt.Errorf("git diff trees: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", false, err
	}
	if len(out) > limit {
		return string(out[:limit]), true, nil
	}
	return string(out), false, nil
}
