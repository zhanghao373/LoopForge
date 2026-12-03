package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"agentflow/internal/domain"
)

const localBranchSnapshotFile = "local-branch-snapshot.json"

type localBranchSource struct {
	Path      string
	GitCommon string
	Base      string
}

type localBranchSnapshot struct {
	WorkspaceBase string
	CommitDate    string
	Sources       []localBranchSource
	Directories   []string
}

func localBranchSources(ctx context.Context, paths []string) ([]localBranchSource, error) {
	sources := make([]localBranchSource, 0, len(paths))
	repositories := make(map[string]bool, len(paths))
	for _, path := range paths {
		root, err := localBranchGit(ctx, path, nil, nil, "rev-parse", "--show-toplevel")
		if err != nil || strings.TrimSpace(string(root)) != path {
			return nil, fmt.Errorf("%s：本地分支交付需要选择 Git 仓库根目录", filepath.Base(path))
		}
		common, err := localBranchGit(ctx, path, nil, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return nil, err
		}
		directory, err := filepath.EvalSymlinks(strings.TrimSpace(string(common)))
		if err != nil {
			return nil, err
		}
		if repositories[directory] {
			return nil, fmt.Errorf("同一个 Git 仓库只需选一个目录：%s", filepath.Base(path))
		}
		repositories[directory] = true
		head, err := localBranchGit(ctx, path, nil, nil, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return nil, fmt.Errorf("%s：原仓库需要已有基线提交", filepath.Base(path))
		}
		sources = append(sources, localBranchSource{Path: path, GitCommon: directory, Base: strings.TrimSpace(string(head))})
	}
	return sources, nil
}

func invocationDeliverySources(ctx context.Context, inv *domain.RunnerInvocation, paths []string) ([]localBranchSource, []string, error) {
	directories := inv.SourceDirectories()
	if len(paths) != len(directories) {
		return nil, nil, fmt.Errorf("本机来源目录与运行快照不一致")
	}
	targets := inv.LocalDeliveryDirectories
	if len(targets) == 0 {
		targets = directories
	}
	selectedPaths := make([]string, 0, len(targets))
	selectedDirs := make([]string, 0, len(targets))
	for i, directory := range directories {
		if slices.Contains(targets, directory) {
			selectedPaths = append(selectedPaths, paths[i])
			selectedDirs = append(selectedDirs, directory)
		}
	}
	if len(selectedDirs) == 0 || len(selectedDirs) != len(targets) {
		return nil, nil, fmt.Errorf("没有可提交的本机 Git 仓库")
	}
	sources, err := localBranchSources(ctx, selectedPaths)
	return sources, selectedDirs, err
}

func saveLocalBranchSnapshot(ctx context.Context, workspace, parent string, sources []localBranchSource, directories []string) error {
	head, err := localBranchGit(ctx, workspace, nil, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	snapshot := localBranchSnapshot{WorkspaceBase: strings.TrimSpace(string(head)), CommitDate: time.Now().UTC().Format(time.RFC3339), Sources: sources, Directories: directories}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	// This file is outside the worktree exposed to the agents and IDE.
	return os.WriteFile(filepath.Join(parent, localBranchSnapshotFile), data, 0o600)
}

func localBranchGit(ctx context.Context, dir string, input []byte, env []string, args ...string) ([]byte, error) {
	gitArgs := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "--literal-pathspecs"}
	command := exec.CommandContext(ctx, "git", append(gitArgs, args...)...)
	command.Dir = dir
	command.Stdin = bytes.NewReader(input)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	command.Env = append(command.Env, env...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w (%s)", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

type localBranchUpdate struct {
	source localBranchSource
	commit string
	exists bool
}

func (d *Daemon) executeLocalBranchDelivery(ctx context.Context, task domain.RunnerTask) execResult {
	if err := d.client.StartTask(ctx, task.ID); err != nil {
		return execResult{status: domain.RunnerTaskFailed, errMsg: err.Error()}
	}
	report, err := d.deliverLocalBranches(ctx, task)
	if err != nil {
		return execResult{status: domain.RunnerTaskFailed, exitCode: 1, errMsg: err.Error()}
	}
	return execResult{status: domain.RunnerTaskSuccess, result: report}
}

func (d *Daemon) deliverLocalBranches(ctx context.Context, task domain.RunnerTask) (string, error) {
	inv := task.Invocation
	if inv == nil || !inv.LocalBranchDelivery || inv.RunID != task.RunID ||
		!strings.HasPrefix(task.RunID, "run-") || safeWorkspaceComponent(task.RunID) != task.RunID {
		return "", fmt.Errorf("缺少本地分支交付授权")
	}
	workspace, err := d.runnerWorkspaceRoot(domain.RunnerWorkspaceRequest{RunID: task.RunID, WorkspaceLayout: domain.RunnerWorkspaceLayoutShared})
	if err != nil {
		return "", err
	}
	unlock := lockInvocationWorkspace(workspace)
	defer unlock()
	parent := filepath.Dir(workspace)
	data, err := os.ReadFile(filepath.Join(parent, localBranchSnapshotFile))
	if err != nil {
		return "", fmt.Errorf("本地分支交付缺少原仓库基线：%w", err)
	}
	var snapshot localBranchSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return "", err
	}
	paths, err := d.resolveLocalSources(invocationSourcePaths(inv))
	if err != nil {
		return "", err
	}
	sources, directories, err := invocationDeliverySources(ctx, inv, paths)
	if err != nil {
		return "", err
	}
	if len(sources) != len(snapshot.Sources) || len(snapshot.Directories) > 0 && !slices.Equal(directories, snapshot.Directories) {
		return "", fmt.Errorf("本机来源目录与运行快照不一致")
	}
	for i, source := range sources {
		if source.Path != snapshot.Sources[i].Path || source.GitCommon != snapshot.Sources[i].GitCommon {
			return "", fmt.Errorf("原仓库已替换：%s", filepath.Base(source.Path))
		}
	}
	return publishLocalBranches(ctx, workspace, snapshot, directories, "codex/sop-"+task.RunID)
}

func publishLocalBranches(ctx context.Context, workspace string, snapshot localBranchSnapshot, directories []string, branch string) (string, error) {
	staging, err := os.MkdirTemp(filepath.Dir(workspace), ".branch-delivery-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	ref := "refs/heads/" + branch
	updates := make([]localBranchUpdate, 0, len(snapshot.Sources))
	_, isolatedErr := os.Stat(filepath.Join(workspace, ".git", isolatedLocalSourceStamp))
	isolated := isolatedErr == nil
	for i, source := range snapshot.Sources {
		dir := directories[i]
		repository, base, pathspec := workspace, snapshot.WorkspaceBase, dir
		if isolated {
			repository = filepath.Join(workspace, filepath.FromSlash(dir))
			root, rootErr := filepath.EvalSymlinks(workspace)
			resolved, sourceErr := filepath.EvalSymlinks(repository)
			if rootErr != nil || sourceErr != nil || resolved != filepath.Join(root, filepath.FromSlash(dir)) {
				return "", fmt.Errorf("无法读取代码副本 %s", dir)
			}
			var err error
			base, err = runnerWorkspaceSnapshotBase(ctx, repository)
			if err != nil || base == "" {
				return "", fmt.Errorf("无法读取代码副本 %s 的基线", dir)
			}
			pathspec = "."
		}
		patch, err := localDeliveryPatch(ctx, staging, repository, base, pathspec)
		if err != nil {
			return "", fmt.Errorf("%s：%w", filepath.Base(source.Path), err)
		}
		update, err := prepareLocalBranch(ctx, staging, ref, snapshot.CommitDate, source, patch)
		if err != nil {
			return "", fmt.Errorf("%s：%w", filepath.Base(source.Path), err)
		}
		updates = append(updates, update)
	}
	// Prepare every repository first. Publishing a ref uses create-only CAS;
	// if another repository fails, remove only refs installed by this attempt.
	var created []localBranchUpdate
	for _, update := range updates {
		if update.exists {
			continue
		}
		if _, err := localBranchGit(ctx, update.source.Path, nil, nil, "update-ref", "--no-deref", ref,
			update.commit, strings.Repeat("0", len(update.commit))); err != nil {
			rollback, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			for _, completed := range created {
				_, undoErr := localBranchGit(rollback, completed.source.Path, nil, nil, "update-ref", "--no-deref", "-d", ref, completed.commit)
				if undoErr != nil {
					err = errors.Join(err, fmt.Errorf("无法撤销 %s 的分支创建：%w", filepath.Base(completed.source.Path), undoErr))
				}
			}
			cancel()
			return "", err
		}
		created = append(created, update)
	}
	var report strings.Builder
	fmt.Fprintf(&report, "本地分支：%s\n", branch)
	for _, update := range updates {
		fmt.Fprintf(&report, "- %s：%s", filepath.Base(update.source.Path), update.commit)
		if update.source.Base == update.commit {
			report.WriteString("（无代码变更）")
		}
		report.WriteByte('\n')
	}
	return report.String(), nil
}

func localDeliveryPatch(ctx context.Context, staging, repository, base, pathspec string) ([]byte, error) {
	gitDir, err := os.MkdirTemp(staging, "capture-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(gitDir)
	if _, err := localBranchGit(ctx, staging, nil, nil, "init", "-q", "--bare", "--template=", gitDir); err != nil {
		return nil, err
	}
	infoDir := filepath.Join(gitDir, "info")
	if err := os.MkdirAll(infoDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(infoDir, "exclude"), []byte("/.agentflow\n"), 0o600); err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(repository)
	if err != nil {
		return nil, err
	}
	objects, err := filepath.EvalSymlinks(filepath.Join(repository, ".git", "objects"))
	if err != nil || objects != filepath.Join(canonical, ".git", "objects") {
		return nil, fmt.Errorf("无法读取工作区 Git 基线")
	}
	env := []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + repository, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects}
	if _, err := localBranchGit(ctx, repository, nil, env, "read-tree", base); err != nil {
		return nil, err
	}
	if _, err := localBranchGit(ctx, repository, nil, env, "add", "-A", "--", pathspec); err != nil {
		return nil, err
	}
	args := []string{"diff", "--cached", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-renames"}
	if pathspec != "." {
		args = append(args, "--relative="+pathspec)
	}
	return localBranchGit(ctx, repository, nil, env, append(args, base, "--", pathspec)...)
}

func prepareLocalBranch(ctx context.Context, staging, ref, date string, source localBranchSource, patch []byte) (localBranchUpdate, error) {
	update := localBranchUpdate{source: source, commit: source.Base}
	index, err := os.MkdirTemp(staging, "index-")
	if err != nil {
		return update, err
	}
	if len(patch) != 0 {
		env := []string{
			"GIT_INDEX_FILE=" + filepath.Join(index, "index"),
			"GIT_AUTHOR_NAME=LoopForge", "GIT_COMMITTER_NAME=LoopForge",
			"GIT_AUTHOR_EMAIL=loopforge@local", "GIT_COMMITTER_EMAIL=loopforge@local",
			"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date,
		}
		if _, err := localBranchGit(ctx, source.Path, nil, env, "read-tree", source.Base); err != nil {
			return update, err
		}
		if _, err := localBranchGit(ctx, source.Path, patch, env, "apply", "--cached", "--whitespace=nowarn", "-"); err != nil {
			return update, fmt.Errorf("工作区变更无法应用到发起运行时的原仓库提交：%w", err)
		}
		tree, err := localBranchGit(ctx, source.Path, nil, env, "write-tree")
		if err != nil {
			return update, err
		}
		commit, err := localBranchGit(ctx, source.Path, nil, env, "-c", "commit.gpgsign=false", "commit-tree",
			strings.TrimSpace(string(tree)), "-p", source.Base, "-m", "LoopForge: "+strings.TrimPrefix(ref, "refs/heads/"))
		if err != nil {
			return update, err
		}
		update.commit = strings.TrimSpace(string(commit))
	}
	existing, err := localBranchGit(ctx, source.Path, nil, nil, "for-each-ref", "--format=%(objectname):%(symref)", ref)
	if err != nil {
		return update, err
	}
	if value := strings.TrimSpace(string(existing)); value != "" {
		if value != update.commit+":" {
			return update, fmt.Errorf("交付分支已存在且内容不同")
		}
		update.exists = true
		return update, nil
	}
	worktrees, err := localBranchGit(ctx, source.Path, nil, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return update, err
	}
	if bytes.Contains(worktrees, []byte("\x00branch "+ref+"\x00")) {
		return update, fmt.Errorf("交付分支已在工作树中检出")
	}
	return update, nil
}

func (d *Daemon) deliverWorkspaceLocalBranch(ctx context.Context, workspace string, request domain.RunnerWorkspaceRequest) domain.RunnerWorkspaceResponse {
	if !strings.HasPrefix(request.RunID, "run-") || safeWorkspaceComponent(request.RunID) != request.RunID {
		return domain.RunnerWorkspaceResponse{Status: 400, Error: "无效的工作区运行标识"}
	}
	unlock := lockInvocationWorkspace(workspace)
	defer unlock()
	parent := filepath.Dir(workspace)
	data, err := os.ReadFile(filepath.Join(parent, localBranchSnapshotFile))
	if err != nil {
		return domain.RunnerWorkspaceResponse{Status: 409, Error: "该目录非 Git 仓库或缺少基线快照，请直接在 VS Code 查看文件"}
	}
	var snapshot localBranchSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil || len(snapshot.Sources) == 0 {
		return domain.RunnerWorkspaceResponse{Status: 409, Error: "本地分支基线快照已损坏"}
	}
	shortID := strings.TrimPrefix(request.RunID, "run-")
	if len(shortID) > 10 {
		shortID = shortID[:10]
	}
	branch := strings.TrimSpace(request.Ref)
	if branch == "" || !strings.HasPrefix(branch, "loopforge/") || strings.ContainsAny(branch, " \t\r\n~^:?*[\\") {
		branch = "loopforge/chat-" + shortID
	}
	ref := "refs/heads/" + branch
	staging, err := os.MkdirTemp(parent, ".chat-branch-delivery-")
	if err != nil {
		return runnerWorkspaceError(err)
	}
	defer os.RemoveAll(staging)

	source := snapshot.Sources[0]
	worktrees, err := localBranchGit(ctx, source.Path, nil, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return runnerWorkspaceError(err)
	}
	if bytes.Contains(worktrees, []byte("\x00branch "+ref+"\x00")) {
		return domain.RunnerWorkspaceResponse{Status: 409, Error: fmt.Sprintf("分支 %s 当前已在原仓库检出，请先切回其他分支再同步", branch)}
	}
	dir := "."
	if len(snapshot.Directories) > 0 && snapshot.Directories[0] != "" {
		dir = snapshot.Directories[0]
	}
	patch, err := localDeliveryPatch(ctx, staging, workspace, snapshot.WorkspaceBase, dir)
	if err != nil {
		return runnerWorkspaceError(err)
	}
	date := time.Now().UTC().Format(time.RFC3339)
	commit := source.Base
	changed := len(patch) > 0
	if changed {
		indexDir, err := os.MkdirTemp(staging, "index-")
		if err != nil {
			return runnerWorkspaceError(err)
		}
		env := []string{
			"GIT_INDEX_FILE=" + filepath.Join(indexDir, "index"),
			"GIT_AUTHOR_NAME=LoopForge", "GIT_COMMITTER_NAME=LoopForge",
			"GIT_AUTHOR_EMAIL=loopforge@local", "GIT_COMMITTER_EMAIL=loopforge@local",
			"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date,
		}
		if _, err := localBranchGit(ctx, source.Path, nil, env, "read-tree", source.Base); err != nil {
			return runnerWorkspaceError(err)
		}
		if _, err := localBranchGit(ctx, source.Path, patch, env, "apply", "--cached", "--whitespace=nowarn", "-"); err != nil {
			return domain.RunnerWorkspaceResponse{Status: 409, Error: fmt.Sprintf("变更无法应用到原仓库基线：%v", err)}
		}
		treeOut, err := localBranchGit(ctx, source.Path, nil, env, "write-tree")
		if err != nil {
			return runnerWorkspaceError(err)
		}
		commitOut, err := localBranchGit(ctx, source.Path, nil, env, "-c", "commit.gpgsign=false", "commit-tree",
			strings.TrimSpace(string(treeOut)), "-p", source.Base, "-m", "LoopForge workspace: "+branch)
		if err != nil {
			return runnerWorkspaceError(err)
		}
		commit = strings.TrimSpace(string(commitOut))
	}
	if _, err := localBranchGit(ctx, source.Path, nil, nil, "update-ref", "--no-deref", ref, commit); err != nil {
		return runnerWorkspaceError(err)
	}
	return runnerWorkspacePayload(map[string]any{
		"branch":     branch,
		"commit":     commit,
		"sourcePath": source.Path,
		"changed":    changed,
	})
}
