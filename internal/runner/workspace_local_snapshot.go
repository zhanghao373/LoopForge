package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"agentflow/internal/domain"
)

const localSourceStamp = "loopforge-local-source"

func runnerWorkspaceSnapshotBase(ctx context.Context, root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, ".git", localSourceStamp))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(data) == 0 {
		// Earlier runners wrote an empty marker. Their snapshot starts with
		// a synthetic root commit, even when a node has advanced HEAD.
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		data, err = exec.CommandContext(ctx, "git", "-C", root, "rev-list", "--first-parent", "--max-parents=0", "HEAD").Output()
		if err != nil {
			return "", fmt.Errorf("读取本机代码快照基线: %w", err)
		}
	}
	base, ok := runnerSafeGitObjectID(string(data))
	if !ok {
		return "", fmt.Errorf("无效的本机代码快照基线")
	}
	return base, nil
}

func runnerCollectSnapshotChanges(ctx context.Context, root, base string, directories []string) ([]runnerWorkspaceChange, []string, string) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	names := []string{}
	for _, directory := range directories {
		if directory != "." {
			names = append(names, directory)
		}
	}
	changes := []runnerWorkspaceChange{}
	paths := map[string]int{}
	rootChanged := false
	add := func(path, code string) {
		if runnerWorkspacePathSensitive(path) {
			return
		}
		if pos, exists := paths[path]; exists {
			// An index deletion can leave a file present but untracked.
			changes[pos].Worktree = "M"
			return
		}
		repository := "workspace"
		for _, name := range names {
			if strings.HasPrefix(path, name+"/") {
				repository = name
				break
			}
		}
		rootChanged = rootChanged || repository == "workspace"
		paths[path] = len(changes)
		index := " "
		if code == "?" {
			index = "?"
		}
		changes = append(changes, runnerWorkspaceChange{Path: path, Repository: repository, Index: index, Worktree: code})
	}

	warning := ""
	out, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", root, "diff", "--no-ext-diff", "--no-renames", "--name-status", "-z", base, "--").Output()
	if err != nil {
		warning = "Git 快照变更读取失败"
	} else {
		items := bytes.Split(out, []byte{0})
		for i := 0; i+1 < len(items); i += 2 {
			if len(items[i]) > 0 && len(items[i+1]) > 0 {
				add(string(items[i+1]), string(items[i][0]))
			}
		}
	}
	untracked, err := runnerListUntrackedWorkspaceFiles(ctx, root)
	if err != nil {
		warning = "Git 快照变更读取失败"
	} else {
		for _, path := range untracked {
			add(string(path), "?")
		}
	}
	workspace, err := os.OpenRoot(root)
	if err == nil {
		defer workspace.Close()
		for i := range changes {
			info, err := workspace.Lstat(filepath.FromSlash(changes[i].Path))
			if err == nil && info.Mode().IsRegular() {
				changes[i].Revision = strconv.FormatInt(info.ModTime().UnixNano(), 10) + ":" + strconv.FormatInt(info.Size(), 10)
			}
		}
	}
	if rootChanged || len(names) == 0 {
		names = append(names, "workspace")
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, names, warning
}

func isIsolatedLocalSourceWorkspace(root string) bool {
	_, err := os.Stat(filepath.Join(root, ".git", isolatedLocalSourceStamp))
	return err == nil
}

func sourceWorkspaceRepositories(directories []string) []domain.RepositoryContext {
	repositories := make([]domain.RepositoryContext, 0, len(directories)+1)
	for _, dir := range directories {
		if strings.HasPrefix(dir, "sources/") && domain.SafeWorkspaceRelPath(dir) {
			repositories = append(repositories, domain.RepositoryContext{WorkspaceDir: dir})
		}
	}
	return append(repositories, domain.RepositoryContext{})
}

func requiredWorkspaceSnapshotBase(ctx context.Context, path string) (string, error) {
	base, err := runnerWorkspaceSnapshotBase(ctx, path)
	if err == nil && base == "" {
		err = fmt.Errorf("找不到本机 Git 副本的运行基线")
	}
	return base, err
}

func runnerCollectIsolatedSourceChanges(ctx context.Context, root string, repositories []domain.RepositoryContext) ([]runnerWorkspaceChange, []string, string) {
	changes, names := []runnerWorkspaceChange{}, []string{}
	var warning string
	for _, repo := range repositories {
		dir := filepath.Join(root, filepath.FromSlash(repo.WorkspaceDir))
		name := runnerGitRepositoryName(repo.WorkspaceDir)
		if repo.WorkspaceDir != "" {
			names = append(names, name)
		}
		base, err := requiredWorkspaceSnapshotBase(ctx, dir)
		if err != nil {
			warning = err.Error()
			continue
		}
		scoped, _, repoWarning := runnerCollectSnapshotChanges(ctx, dir, base, nil)
		if repoWarning != "" {
			warning = repoWarning
		}
		if repo.WorkspaceDir == "" && len(scoped) > 0 {
			names = append(names, name)
		}
		for i := range scoped {
			scoped[i].Repository = name
			scoped[i].Path = filepath.ToSlash(filepath.Join(repo.WorkspaceDir, scoped[i].Path))
		}
		changes = append(changes, scoped...)
	}
	return changes, names, warning
}

func isolatedSourceForFile(repositories []domain.RepositoryContext, raw string) domain.RepositoryContext {
	path, err := runnerWorkspaceLogicalPath(raw)
	if err == nil {
		for _, repo := range repositories {
			if repo.WorkspaceDir != "" && strings.HasPrefix(path, repo.WorkspaceDir+"/") {
				return repo
			}
		}
	}
	return domain.RepositoryContext{}
}

func runnerReadIsolatedSourceDiff(ctx context.Context, root string, repositories []domain.RepositoryContext) (string, bool, error) {
	var combined strings.Builder
	for _, repo := range repositories {
		base, err := requiredWorkspaceSnapshotBase(ctx, filepath.Join(root, filepath.FromSlash(repo.WorkspaceDir)))
		if err != nil {
			return "", false, err
		}
		diff, truncated, err := runnerReadWorkspaceDiff(ctx, root, []domain.RepositoryContext{repo}, "", base)
		if err != nil {
			return "", false, err
		}
		combined.WriteString(diff)
		if combined.Len() > runnerWorkspaceFileLimit {
			return combined.String()[:runnerWorkspaceFileLimit], true, nil
		}
		if truncated {
			return combined.String(), true, nil
		}
	}
	return combined.String(), false, nil
}
