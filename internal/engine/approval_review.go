package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

func (e *Engine) OpenApprovalReview(ctx context.Context, runID, nodeID string, expected domain.NodeDecisionExpectation) (*domain.ApprovalReview, error) {
	token, err := e.BeginConversationWorkspaceUse(runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = e.repo.FinishWorkspaceUse(runID, token, time.Now().UTC(), nil, "") }()
	run, ok := e.repo.RunState(runID)
	if !ok || !run.ApprovalReviewWaiting(nodeID) || sharesWorkspace(run) {
		return nil, fmt.Errorf("本次审核的工作区当前不可编辑")
	}
	if err = checkNodeExpectation(run, []NodeExpectation{{NodeID: nodeID, Status: expected.Status, Attempt: expected.Attempt, ReworkCount: expected.ReworkCount}}); err != nil {
		return nil, err
	}
	if !approvalWorkspaceSupported(run) {
		return nil, fmt.Errorf("AI 交互需要 Docker 或 native 工作区")
	}
	node := run.Nodes[nodeID]
	files := approvalWorkspaceFiles(run, nodeID)
	if len(files) == 0 {
		return nil, fmt.Errorf("本次审核没有可编辑的文本产物")
	}
	if err = e.migrateApprovalDrafts(ctx, run, node.ApprovalReview, files); err != nil {
		return nil, err
	}
	if node.ApprovalReview != nil && !legacyApprovalReview(node.ApprovalReview) {
		return node.ApprovalReview, e.archiveApprovalDrafts(ctx, run, nodeID)
	}
	var missing []domain.WorkspaceArtifactFile
	for _, file := range files {
		if _, err := e.readApprovalReviewFile(ctx, run, file.Path); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, approvalRestoreFile(file.Path, file.artifact.Content))
		} else if err != nil {
			return nil, err
		}
	}
	if _, err = e.restoreWorkspaceFiles(ctx, run, missing); err != nil {
		return nil, err
	}
	for _, file := range missing {
		if _, err = e.readApprovalReviewFile(ctx, run, file.Path); err != nil {
			return nil, err
		}
	}
	if err = e.archiveApprovalDrafts(ctx, run, nodeID); err != nil {
		return nil, err
	}
	review := &domain.ApprovalReview{}
	if node.ApprovalReview != nil {
		review.SessionID = node.ApprovalReview.SessionID
	} else {
		key := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d/%d/%d", runID, nodeID, node.Attempt, node.ReworkCount, node.FinishedAt.UnixNano())))
		review.SessionID = fmt.Sprintf("sop-review-%x", key[:16])
	}
	for _, file := range files {
		review.Files = append(review.Files, file.ApprovalReviewFile)
	}
	if err = e.repo.SetApprovalReviewAtRevision(run, nodeID, review); err != nil {
		return nil, err
	}
	e.publish(runID)
	return review, nil
}

const approvalLegacyDraftPrefix = runtime.LegacyApprovalDrafts

func approvalDraftArchiveDirectory(run domain.Run, nodeID string) string {
	for otherID, other := range run.Nodes {
		if otherID == nodeID || other.Status != "waiting_approval" || other.ApprovalReview == nil || !legacyApprovalReview(other.ApprovalReview) {
			continue
		}
		// Leave the other gate's working drafts available for conflict resolution.
		if review := run.Nodes[nodeID].ApprovalReview; review != nil {
			for _, file := range review.Files {
				parts := strings.SplitN(file.Path, "/", 3)
				if len(parts) == 3 && parts[0] == approvalLegacyDraftPrefix {
					return path.Join(parts[0], parts[1])
				}
			}
		}
		return ""
	}
	return approvalLegacyDraftPrefix
}

func (e *Engine) archiveApprovalDrafts(ctx context.Context, run domain.Run, nodeID string) error {
	dir := approvalDraftArchiveDirectory(run, nodeID)
	if dir == "" {
		return nil
	}
	if e.defaultExecutionRunner(run) == "" && !e.foreignWorkspaceBind(run) {
		root, reason := e.LocalRunWorkspace(run)
		if reason != "" {
			return fmt.Errorf("%s", reason)
		}
		if err := runtime.ArchiveApprovalDrafts(e.sandboxes.Root(), root, dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("移出旧审核目录 %s：%w", dir, err)
		}
		return nil
	}
	request := domain.RunnerWorkspaceRequest{
		RunID: run.ID, Operation: domain.RunnerWorkspaceOperationArchiveReviewDrafts, Path: dir,
		RunStatus: run.Status, RunKind: run.Kind, WorkspaceLayout: run.ExecutionContext.RunnerWorkspaceLayout,
	}
	response, err := e.requestWorkspaceCheckpoint(ctx, run, request)
	if err != nil {
		return err
	}
	if unsupportedApprovalDraftOperation(response) {
		// Older runners can still open clean workspaces. They must upgrade
		// before proceeding if there are files to move out of the workspace.
		request.Operation = domain.RunnerWorkspaceOperationTree
		probe, err := e.requestWorkspaceCheckpoint(ctx, run, request)
		if err != nil {
			return err
		}
		if probe.Status == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("请更新执行机器的 Runner 后重试，旧审核目录 %s 需要移出工作区", dir)
	}
	if response.Error != "" && response.Status != http.StatusNotFound {
		return fmt.Errorf("移出旧审核目录 %s：%s", dir, response.Error)
	}
	return nil
}

func unsupportedApprovalDraftOperation(response domain.RunnerWorkspaceResponse) bool {
	return response.Status == http.StatusBadRequest && response.Error == "unsupported workspace operation"
}

type approvalWorkspaceFile struct {
	domain.ApprovalReviewFile
	artifact domain.Artifact
	declared bool
}

func approvalWorkspaceSupported(run domain.Run) bool {
	snapshot := run.WorkflowSnapshot.SandboxSnapshot
	return snapshot == nil || domain.ConversationSandboxDriver(snapshot.Profile.Driver)
}

// A physical path belongs to the latest output at that location. An older
// output with a reused path retains its own archived version for downstream.
func approvalWorkspaceFiles(run domain.Run, nodeID string) []approvalWorkspaceFile {
	declared := map[string]map[string]bool{}
	for _, node := range run.WorkflowSnapshot.Nodes {
		if nr := run.Nodes[node.ID]; nr != nil {
			node.ArtifactOutputs = localSOPDocumentContracts(run, node, node.ArtifactOutputs, nr.Attempt)
		}
		if paths := artifactOutputFiles(run, node); len(paths) > 0 {
			declared[node.ID] = map[string]bool{}
			for _, rel := range paths {
				declared[node.ID][rel] = true
			}
		}
	}
	owners := map[string]domain.Artifact{}
	review := run.Nodes[nodeID].ApprovalReview
	for _, artifact := range run.Artifacts {
		producer := run.Nodes[artifact.NodeID]
		if producer == nil || producer.Attempt != artifact.Attempt || producer.Status != "succeeded" && producer.Status != "waiting_approval" ||
			artifact.Name == "decision" || artifact.Name == "repository-patch" {
			continue
		}
		if rel := approvalArtifactPath(artifact); rel != "" {
			if artifact.Name == "result" && artifact.Path == "result.md" && !declared[artifact.NodeID][rel] && !approvalHasFile(review, artifact.ID, rel) {
				continue
			}
			older := owners[rel]
			if older.ID == "" || artifact.CreatedAt.After(older.CreatedAt) || artifact.CreatedAt.Equal(older.CreatedAt) && artifact.ID > older.ID {
				owners[rel] = artifact
			}
		}
	}
	current := map[string]bool{nodeID: true}
	upstream := ancestors(run.WorkflowSnapshot, nodeID)
	var files []approvalWorkspaceFile
	for _, artifact := range latestInputArtifacts(run.Artifacts, current, upstream) {
		rel := approvalArtifactPath(artifact)
		producer := run.Nodes[artifact.NodeID]
		// A2A outputs live in the artifact store. A file at the same path
		// in the local workspace is not a revision of that remote output.
		if producer != nil && producer.A2ATaskID != "" {
			continue
		}
		if rel == "" || owners[rel].ID != artifact.ID || producer == nil || producer.Status != "succeeded" && artifact.NodeID != nodeID ||
			!strings.HasPrefix(artifact.MediaType, "text/") || !approvalArtifactText(artifact.Content) {
			continue
		}
		files = append(files, approvalWorkspaceFile{
			ApprovalReviewFile: domain.ApprovalReviewFile{ArtifactID: artifact.ID, Path: rel},
			artifact:           artifact,
			declared:           declared[artifact.NodeID][rel],
		})
	}
	// The IDE opens the first file. Lead with the outputs this gate directly
	// reviews while leaving preceding artifacts accessible in the workspace.
	direct := map[string]bool{nodeID: true}
	for _, edge := range run.WorkflowSnapshot.Edges {
		if edge.Target == nodeID {
			direct[edge.Source] = true
		}
	}
	slices.SortStableFunc(files, func(a, b approvalWorkspaceFile) int {
		switch {
		case direct[a.artifact.NodeID] == direct[b.artifact.NodeID]:
			return 0
		case direct[a.artifact.NodeID]:
			return -1
		default:
			return 1
		}
	})
	return files
}

func approvalArtifactPath(artifact domain.Artifact) string {
	rel, ok := artifactRelPath(artifact.RepositoryDir, artifact.Path)
	if !ok || !runtime.SafeApprovalArtifactPath(rel) || rel == approvalLegacyDraftPrefix || strings.HasPrefix(rel, approvalLegacyDraftPrefix+"/") {
		return ""
	}
	return rel
}

func approvalArtifactText(content string) bool {
	return len(content) <= maxArtifactBytes && utf8.ValidString(content) && !strings.ContainsRune(content, 0)
}

func approvalRestoreFile(rel, content string) domain.WorkspaceArtifactFile {
	return domain.WorkspaceArtifactFile{Path: rel, Content: content, SHA256: runtime.WorkspaceContentSHA(content)}
}

// The internal transport also serves workers that cannot read the checkout
// directly. Restrict it to actual outputs and drafts of a waiting gate.
func approvalWorkspaceOperation(run domain.Run, request domain.RunnerWorkspaceRequest) bool {
	read := request.Operation == domain.RunnerWorkspaceOperationFile
	write := request.Operation == domain.RunnerWorkspaceOperationWrite
	draftRead := request.Operation == domain.RunnerWorkspaceOperationReadReviewDraft
	archive := request.Operation == domain.RunnerWorkspaceOperationArchiveReviewDrafts || request.Operation == domain.RunnerWorkspaceOperationTree
	if (!read && !write && !draftRead && !archive) || request.Ref != "" || !runtime.SafeApprovalArtifactPath(request.Path) {
		return false
	}
	for nodeID, node := range run.Nodes {
		if !run.ApprovalReviewWaiting(nodeID) {
			continue
		}
		if archive {
			if request.Path == approvalDraftArchiveDirectory(run, nodeID) {
				return true
			}
			continue
		}
		drafts := map[string]bool{}
		if node.ApprovalReview != nil {
			for _, file := range node.ApprovalReview.Files {
				if strings.HasPrefix(file.Path, approvalLegacyDraftPrefix+"/") {
					if draftRead && file.Path == request.Path {
						return true
					}
					drafts[file.ArtifactID] = true
				}
			}
		}
		for _, file := range approvalWorkspaceFiles(run, nodeID) {
			if file.Path == request.Path && (read || write && drafts[file.ArtifactID] && approvalArtifactText(request.Content) &&
				request.ExpectedSHA256 == runtime.WorkspaceContentSHA(file.artifact.Content)) {
				return true
			}
		}
	}
	return false
}

// A blank path lets the caller preview the immutable archive, for artifacts
// without an editable file and for old runs with archive-only outputs.
func (e *Engine) ApprovalWorkspaceArtifact(ctx context.Context, run domain.Run, nodeID, artifactID string) (domain.WorkspaceArtifactFile, error) {
	if !run.ApprovalReviewWaiting(nodeID) || sharesWorkspace(run) || !approvalWorkspaceSupported(run) {
		return domain.WorkspaceArtifactFile{}, nil
	}
	review := run.Nodes[nodeID].ApprovalReview
	for _, file := range approvalWorkspaceFiles(run, nodeID) {
		if file.ArtifactID != artifactID {
			continue
		}
		content, err := e.readApprovalReviewFile(ctx, run, file.Path)
		source := file.Path
		if draft := approvalLegacyDraftPath(review, artifactID); draft != "" {
			resolved, resolveErr := e.resolveApprovalDraft(ctx, run, file, draft, content, err)
			if resolveErr == nil && (err != nil || content != resolved) {
				source = draft
			}
			content, err = resolved, resolveErr
		}
		if errors.Is(err, fs.ErrNotExist) && review == nil && !file.declared {
			return domain.WorkspaceArtifactFile{}, nil
		}
		if err != nil {
			return domain.WorkspaceArtifactFile{}, err
		}
		return approvalRestoreFile(source, content), nil
	}
	return domain.WorkspaceArtifactFile{}, nil
}

func (e *Engine) readApprovalReviewFile(ctx context.Context, run domain.Run, file string) (string, error) {
	legacy := strings.HasPrefix(file, approvalLegacyDraftPrefix+"/")
	if e.defaultExecutionRunner(run) == "" && !e.foreignWorkspaceBind(run) {
		root, reason := e.LocalRunWorkspace(run)
		if reason != "" {
			return "", fmt.Errorf("%s", reason)
		}
		var content string
		var err error
		if legacy {
			content, err = runtime.ReadLegacyApprovalDraft(e.sandboxes.Root(), root, file)
		} else {
			content, err = runtime.ReadApprovalReviewFile(root, file)
		}
		if err != nil {
			return "", fmt.Errorf("读取审核产物 %s：%w", file, err)
		}
		return content, nil
	}
	request := domain.RunnerWorkspaceRequest{
		RunID: run.ID, Operation: domain.RunnerWorkspaceOperationFile, Path: file,
		RunStatus: run.Status, RunKind: run.Kind, WorkspaceLayout: run.ExecutionContext.RunnerWorkspaceLayout,
	}
	if legacy {
		request.Operation = domain.RunnerWorkspaceOperationReadReviewDraft
	}
	response, err := e.requestWorkspaceCheckpoint(ctx, run, request)
	if err == nil && legacy && unsupportedApprovalDraftOperation(response) {
		request.Operation = domain.RunnerWorkspaceOperationFile
		response, err = e.requestWorkspaceCheckpoint(ctx, run, request)
	}
	if err != nil {
		return "", err
	}
	if response.Status == http.StatusNotFound {
		return "", fmt.Errorf("读取审核产物 %s：%w", file, fs.ErrNotExist)
	}
	if response.Error != "" {
		return "", fmt.Errorf("读取审核产物 %s：%s", file, response.Error)
	}
	var result struct {
		Content *string
		SHA256  string
	}
	if err = json.Unmarshal(response.Payload, &result); err != nil {
		return "", err
	}
	if result.Content == nil || !approvalArtifactText(*result.Content) || result.SHA256 != "" && runtime.WorkspaceContentSHA(*result.Content) != result.SHA256 {
		return "", fmt.Errorf("执行机器未返回有效的文本产物 %s", file)
	}
	return *result.Content, nil
}

// Fold an existing draft into its output once. Preflight all files so a conflict
// leaves every copy intact. A partial failure can retry after matching writes.
func (e *Engine) migrateApprovalDrafts(ctx context.Context, run domain.Run, review *domain.ApprovalReview, files []approvalWorkspaceFile) error {
	if review == nil || !legacyApprovalReview(review) {
		return nil
	}
	canonical := make(map[string]approvalWorkspaceFile, len(files))
	for _, file := range files {
		canonical[file.ArtifactID] = file
	}
	var missing []domain.WorkspaceArtifactFile
	var writes []domain.RunnerWorkspaceRequest
	for _, draft := range review.Files {
		file, ok := canonical[draft.ArtifactID]
		if !ok {
			return fmt.Errorf("旧审核稿 %s 无法对应到当前产物，请保留该文件并核对工作区", draft.Path)
		}
		if draft.Path == file.Path {
			continue
		}
		current, readErr := e.readApprovalReviewFile(ctx, run, file.Path)
		content, err := e.resolveApprovalDraft(ctx, run, file, draft.Path, current, readErr)
		if err != nil {
			return err
		}
		switch {
		case errors.Is(readErr, fs.ErrNotExist):
			missing = append(missing, approvalRestoreFile(file.Path, content))
		case current != content:
			writes = append(writes, domain.RunnerWorkspaceRequest{
				RunID: run.ID, Operation: domain.RunnerWorkspaceOperationWrite, Path: file.Path, Content: content,
				ExpectedSHA256: runtime.WorkspaceContentSHA(current),
				RunStatus:      run.Status, RunKind: run.Kind, WorkspaceLayout: run.ExecutionContext.RunnerWorkspaceLayout,
			})
		}
	}
	for _, write := range writes {
		if e.defaultExecutionRunner(run) == "" && !e.foreignWorkspaceBind(run) {
			root, reason := e.LocalRunWorkspace(run)
			if reason != "" {
				return fmt.Errorf("%s", reason)
			}
			if _, err := runtime.WriteWorkspaceFile(root, write.Path, write.Content, write.ExpectedSHA256); err != nil {
				return err
			}
			continue
		}
		response, err := e.requestWorkspaceCheckpoint(ctx, run, write)
		if err != nil {
			return err
		}
		if response.Error != "" {
			return fmt.Errorf("迁移审核产物 %s：%s", write.Path, response.Error)
		}
	}
	if _, err := e.restoreWorkspaceFiles(ctx, run, missing); err != nil {
		return err
	}
	for _, file := range missing {
		content, err := e.readApprovalReviewFile(ctx, run, file.Path)
		if err != nil {
			return err
		}
		if content != file.Content {
			return fmt.Errorf("工作区产物 %s 在迁移期间已变化，请重新打开审核", file.Path)
		}
	}
	return nil
}

func (e *Engine) resolveApprovalDraft(ctx context.Context, run domain.Run, file approvalWorkspaceFile, draft, current string, readErr error) (string, error) {
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return "", readErr
	}
	content, err := e.readApprovalReviewFile(ctx, run, draft)
	if err != nil {
		return "", err
	}
	switch {
	case readErr != nil || current == file.artifact.Content:
		return content, nil
	case current == content || content == file.artifact.Content:
		return current, nil
	default:
		return "", fmt.Errorf("旧审核稿 %s 和工作区产物 %s 都有不同改动，请先合并并将两处保存成相同内容", draft, file.Path)
	}
}

func approvalLegacyDraftPath(review *domain.ApprovalReview, artifactID string) string {
	if review != nil {
		for _, file := range review.Files {
			if file.ArtifactID == artifactID && strings.HasPrefix(file.Path, approvalLegacyDraftPrefix+"/") {
				return file.Path
			}
		}
	}
	return ""
}

func approvalHasFile(review *domain.ApprovalReview, artifactID, rel string) bool {
	if review != nil {
		for _, file := range review.Files {
			if file.ArtifactID == artifactID && (file.Path == rel || strings.HasPrefix(file.Path, approvalLegacyDraftPrefix+"/")) {
				return true
			}
		}
	}
	return false
}

func legacyApprovalReview(review *domain.ApprovalReview) bool {
	for _, file := range review.Files {
		if strings.HasPrefix(file.Path, approvalLegacyDraftPrefix+"/") {
			return true
		}
	}
	return false
}

func (e *Engine) publishApprovalReview(ctx context.Context, run *domain.Run, nodeID string, files []approvalWorkspaceFile) error {
	node := run.Nodes[nodeID]
	if err := e.migrateApprovalDrafts(ctx, *run, node.ApprovalReview, files); err != nil {
		return err
	}
	legacy := node.ApprovalReview != nil && legacyApprovalReview(node.ApprovalReview)
	for _, file := range files {
		original := file.artifact
		content, err := e.readApprovalReviewFile(ctx, *run, file.Path)
		if errors.Is(err, fs.ErrNotExist) && node.ApprovalReview == nil && !file.declared {
			// Historical or virtual output may only exist in the archive.
			continue
		}
		if err != nil {
			return err
		}
		if content == original.Content {
			continue
		}
		// Keep the same logical input path for every downstream consumer.
		revised := newArtifact(run.ID, original.NodeID, original.Attempt, original.Name, original.Path, original.MediaType, []byte(content))
		revised.RepositoryDir = original.RepositoryDir
		run.Artifacts = append(run.Artifacts, revised)
	}
	if err := e.archiveApprovalDrafts(ctx, *run, nodeID); err != nil {
		return err
	}
	if review := node.ApprovalReview; legacy {
		updated := &domain.ApprovalReview{SessionID: review.SessionID}
		for _, file := range files {
			updated.Files = append(updated.Files, file.ApprovalReviewFile)
		}
		node.ApprovalReview = updated
	}
	return nil
}
