package runner

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"agentflow/internal/domain"
)

func (d *Daemon) openLocalArtifact(ctx context.Context, artifact *domain.RunnerLocalArtifact) domain.RunnerWorkspaceResponse {
	if runtime.GOOS != "darwin" {
		return domain.RunnerWorkspaceResponse{Status: http.StatusConflict, Error: "仅支持在 Mac 上打开产物"}
	}
	file, err := exportLocalArtifact(d.cfg.DefaultWorkspaceRoot, artifact)
	if err != nil {
		return runnerWorkspaceError(err)
	}
	if err := exec.CommandContext(ctx, "/usr/bin/open", file).Run(); err != nil {
		return domain.RunnerWorkspaceResponse{Status: http.StatusConflict, Error: "Mac 无法使用默认应用打开此文件，请检查文件关联"}
	}
	return runnerWorkspacePayload(map[string]bool{"opened": true})
}

func exportLocalArtifact(root string, artifact *domain.RunnerLocalArtifact) (string, error) {
	if artifact == nil || len(artifact.Content) > domain.RunnerLocalArtifactLimit {
		return "", fmt.Errorf("产物超出本地打开限制")
	}
	name := artifact.Filename
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\:") ||
		strings.ContainsFunc(name, unicode.IsControl) || len(name) > 200 {
		return "", fmt.Errorf("产物文件名无效")
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".txt", ".json", ".csv", ".tsv", ".patch", ".diff", ".pdf", ".docx", ".xlsx", ".pptx",
		".html", ".htm", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg":
	default:
		return "", fmt.Errorf("此文件类型请先下载再打开")
	}
	base := filepath.Join(root, "opened-artifacts")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(base, "artifact-")
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, artifact.Content, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return file, nil
}
