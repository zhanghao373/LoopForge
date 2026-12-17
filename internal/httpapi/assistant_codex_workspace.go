package httpapi

import (
	"agentflow/internal/codexlogin"
	"agentflow/internal/domain"
	"agentflow/internal/repo"

	"github.com/gin-gonic/gin"
)

// Only an unbound private draft can start a platform-owned Codex workspace.
// Never fall back to the user's default Runner or its source directories.
func (h *assistantHandlers) bindCodexWorkspace(c *gin.Context) {
	user, ok := h.requestUser(c.Request, false)
	if !ok || user == nil || user.IsGuest || c.GetHeader("Authorization") != "" || !codexlogin.Available(user.ID) {
		c.JSON(403, gin.H{"error": "请先在个人凭证中登录 Codex 沙箱"})
		return
	}
	id := c.Param("id")
	saved, ok := h.repo.AssistantSession(user.ID, id)
	if !ok || saved.Shared || saved.ExecutionLocked() || saved.Execution().RunnerID != "" ||
		saved.Execution().Pool != domain.ExecutionModeCloud || saved.SandboxProfileID != repo.GenericDockerSandboxID {
		c.JSON(409, gin.H{"error": "请新建私人对话，选择平台沙箱和 Docker 隔离沙箱"})
		return
	}
	if saved.ProjectID == "" || !h.projectWriterAllowed(c, saved.ProjectID, user.ID) {
		c.JSON(403, gin.H{"error": "请先选择有写入权限的项目"})
		return
	}
	if g, busy := h.readGeneration(user.ID, id); busy && g.Status == "running" {
		c.JSON(409, gin.H{"error": "请先停止当前回复"})
		return
	}
	if runner, err := h.engine.ConversationCloudRunner(saved.ProjectID); err != nil || runner != "" {
		c.JSON(409, gin.H{"error": "项目已绑定云端执行池，无法使用平台沙箱登录"})
		return
	}
	run, err := h.engine.StartConversationWorkspace("Codex 沙箱 · "+saved.Title, domain.TelemetryContext{
		ProjectID: saved.ProjectID, ResponsibleUserID: user.ID, ExecutionPinned: true, ExecutionMode: domain.ExecutionModeCloud,
	}, repo.GenericDockerSandboxID)
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	if err = h.repo.SetAssistantSessionWorkspaceRun(user.ID, id, saved.ProjectID, run.ID, true); err != nil {
		_ = h.engine.Cancel(run.ID)
		_ = h.engine.ReleaseConversationWorkspace(run.ID)
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	if err = h.repo.SetAssistantRuntimeMode(user.ID, id, saved.ProjectID, domain.AssistantModeWorkspace); err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	updated, _ := h.repo.AssistantSession(user.ID, id)
	c.JSON(200, updated)
}
