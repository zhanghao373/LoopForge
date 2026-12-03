package httpapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"

	"github.com/gin-gonic/gin"
)

func (h *runsHandlers) openLocalArtifact(c *gin.Context) {
	user, ok := h.requestUser(c.Request, true)
	if !ok || user == nil || user.ID <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请先登录"})
		return
	}
	run, ok := h.repo.RunState(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "运行不存在"})
		return
	}
	ec := run.ExecutionContext
	runner, found := h.repo.Runner(ec.ExecutionRunnerID)
	if !runtime.PersonalExecutorsOnly() || ec.ExecutionMode != domain.ExecutionModeRunner ||
		ec.ExecutionPool == domain.ExecutionModeCloud || !found || runner.OwnerUserID != user.ID {
		c.JSON(http.StatusForbidden, gin.H{"error": "仅可在自己的本机执行机器上打开产物"})
		return
	}
	if runner.OS != "darwin" || runner.Status != domain.RunnerStatusOnline || !runner.SupportsLocalBranchDelivery() {
		c.JSON(http.StatusConflict, gin.H{"error": "请确认 Mac 执行机器在线并已升级"})
		return
	}
	artifact, ok := h.repo.Artifact(run.ID, c.Param("name"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "产物不存在"})
		return
	}
	content := []byte(artifact.Content)
	if len(content) > domain.RunnerLocalArtifactLimit || fmt.Sprintf("%x", sha256.Sum256(content)) != artifact.SHA256 {
		c.JSON(http.StatusConflict, gin.H{"error": "产物大小或内容校验失败"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()
	response, err := h.runnerControls.requestWorkspace(ctx, runner.ID, domain.RunnerWorkspaceRequest{
		RunID: run.ID, Operation: domain.RunnerWorkspaceOperationOpenArtifact,
		LocalArtifact: &domain.RunnerLocalArtifact{Filename: archivedArtifactFilename(artifact), Content: content},
	})
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "无法连接本机执行机器"})
		return
	}
	if response.Status != http.StatusOK {
		c.JSON(http.StatusConflict, gin.H{"error": response.Error})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
