package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
)

type runnerGitSnapshotTarget struct {
	key          string
	label        string
	path         string
	explicitBase string
}

func runnerActiveGitTargets(ctx context.Context, root string, isolated bool, repositories []domain.RepositoryContext) ([]runnerGitSnapshotTarget, error) {
	if isolated {
		targets := make([]runnerGitSnapshotTarget, 0, len(repositories))
		for _, repo := range repositories {
			dir := filepath.Join(root, filepath.FromSlash(repo.WorkspaceDir))
			if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
				continue
			}
			base, err := runnerWorkspaceSnapshotBase(ctx, dir)
			if err != nil {
				return nil, err
			}
			key := runnerGitRepositoryName(repo.WorkspaceDir)
			targets = append(targets, runnerGitSnapshotTarget{
				key:          key,
				label:        filepath.ToSlash(repo.WorkspaceDir),
				path:         dir,
				explicitBase: base,
			})
		}
		return targets, nil
	}

	base, err := runnerWorkspaceSnapshotBase(ctx, root)
	if err != nil {
		return nil, err
	}
	if base != "" {
		return []runnerGitSnapshotTarget{{
			key:          "workspace",
			label:        "",
			path:         root,
			explicitBase: base,
		}}, nil
	}

	var targets []runnerGitSnapshotTarget
	seen := map[string]bool{}
	for _, repo := range runnerWorkspaceRepositoryRoots(root, repositories) {
		if _, err := os.Stat(filepath.Join(repo.path, ".git")); err != nil {
			continue
		}
		key := runnerGitRepositoryName(repo.label)
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, runnerGitSnapshotTarget{
			key:   key,
			label: repo.label,
			path:  repo.path,
		})
	}
	return targets, nil
}

func runnerSnapshotWorkspaceTrees(ctx context.Context, root string, isolated bool, repositories []domain.RepositoryContext) (map[string]string, map[string]string, error) {
	targets, err := runnerActiveGitTargets(ctx, root, isolated, repositories)
	if err != nil {
		return nil, nil, err
	}
	baseTrees := make(map[string]string, len(targets))
	headTrees := make(map[string]string, len(targets))
	for _, target := range targets {
		if base, baseErr := gitwork.ResolveBaseTree(ctx, target.path, target.explicitBase); baseErr == nil && base != "" {
			baseTrees[target.key] = base
		}
		head, snapErr := gitwork.SnapshotWorktreeTree(ctx, target.path)
		if snapErr != nil {
			return nil, nil, snapErr
		}
		headTrees[target.key] = head
	}
	return baseTrees, headTrees, nil
}

func runnerDiffWorkspaceTrees(
	ctx context.Context,
	root string,
	isolated bool,
	repositories []domain.RepositoryContext,
	beforeTrees, afterTrees map[string]string,
	rawPath string,
) (string, bool, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath != "" {
		_, rel, err := runnerResolveWorkspacePath(root, rawPath, false)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		if err != nil {
			rel, err = runnerWorkspaceLogicalPath(rawPath)
			if err != nil {
				return "", false, err
			}
		}
		rawPath = rel
	}
	targets, err := runnerActiveGitTargets(ctx, root, isolated, repositories)
	if err != nil {
		return "", false, err
	}
	var combined strings.Builder
	for _, target := range targets {
		before := strings.TrimSpace(beforeTrees[target.key])
		if before == "" {
			resolved, baseErr := gitwork.ResolveBaseTree(ctx, target.path, target.explicitBase)
			if baseErr != nil {
				continue
			}
			before = resolved
		}
		after := strings.TrimSpace(afterTrees[target.key])
		if after == "" {
			live, snapErr := gitwork.SnapshotWorktreeTree(ctx, target.path)
			if snapErr != nil {
				return "", false, snapErr
			}
			after = live
		}
		if before == after {
			continue
		}
		rel := rawPath
		if target.label != "" {
			prefix := strings.TrimSuffix(target.label, "/") + "/"
			if rawPath != "" && !strings.HasPrefix(rawPath, prefix) {
				continue
			}
			rel = strings.TrimPrefix(rawPath, prefix)
		}
		diff, truncated, diffErr := gitwork.DiffTreeObjects(ctx, target.path, before, after, target.label, rel, runnerWorkspaceFileLimit)
		if diffErr != nil {
			return "", false, diffErr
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

func runnerRestoreWorkspaceTrees(
	ctx context.Context,
	root string,
	isolated bool,
	repositories []domain.RepositoryContext,
	targetTrees map[string]string,
) error {
	if len(targetTrees) == 0 {
		return nil
	}
	targets, err := runnerActiveGitTargets(ctx, root, isolated, repositories)
	if err != nil {
		return err
	}
	for _, target := range targets {
		want := strings.TrimSpace(targetTrees[target.key])
		if want == "" {
			continue
		}
		if err := gitwork.RestoreWorktreeTree(ctx, target.path, want); err != nil {
			return err
		}
	}
	return nil
}
