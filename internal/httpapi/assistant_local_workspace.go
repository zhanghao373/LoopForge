package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"

	"github.com/gin-gonic/gin"
)

// bindLocalWorkspace attaches an isolated workspace, optionally with a local Git worktree,
// to a conversation before (or between) turns so coding CLIs (Codex, Cursor,
// Antigravity, Claude Code) run directly inside the project tree with full
// native tools from Turn #1.
func (h *assistantHandlers) bindLocalWorkspace(c *gin.Context) {
	if !runtime.PersonalExecutorsOnly() {
		c.JSON(http.StatusNotFound, gin.H{"error": "当前部署模式未启用本机目录工作区"})
		return
	}
	user, ok := h.requestUser(c.Request, true)
	if !ok || user.ID <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请先登录"})
		return
	}
	sessionID := strings.TrimSpace(c.Param("id"))
	owner, _, err := h.conversationScope(c, sessionID, "", "", user.ID)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		return
	}
	saved, exists := h.repo.AssistantSession(owner, sessionID)
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
		return
	}
	if g, busy := h.readGeneration(owner, saved.ID); busy && g.Status == "running" {
		c.JSON(http.StatusConflict, gin.H{"error": "请先等待或停止当前回复再切换代码目录"})
		return
	}

	var body struct {
		SourcePath string `json:"sourcePath"`
		ProjectID  string `json:"projectId,omitempty"`
		RunnerID   string `json:"runnerId,omitempty"`
	}
	if !decodeLimit(c, &body, 16<<10) {
		return
	}
	rawSource := strings.TrimSpace(body.SourcePath)
	if rawSource == "" && saved.SandboxProfileID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择本机代码目录"})
		return
	}

	projectID := strings.TrimSpace(saved.ProjectID)
	if projectID == "" {
		projectID = strings.TrimSpace(body.ProjectID)
	}
	if projectID == "" {
		if _, hasLocalSOP := h.repo.Project("local-sop"); hasLocalSOP {
			projectID = "local-sop"
		} else {
			for _, p := range h.repo.Projects() {
				if h.projectWriterAllowed(c, p.ID, user.ID) {
					projectID = p.ID
					break
				}
			}
		}
	}
	if projectID == "" || !h.projectWriterAllowed(c, projectID, user.ID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "请先选择有写入权限的项目"})
		return
	}

	runnerID := strings.TrimSpace(saved.Execution().RunnerID)
	if runnerID == "" {
		runnerID = strings.TrimSpace(body.RunnerID)
	}
	if runnerID == "" {
		runnerID = h.repo.DefaultRunner(user.ID)
	}
	runner, foundRunner := h.repo.Runner(runnerID)
	if !foundRunner || runner.OwnerUserID != user.ID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先绑定并选择在线的本机执行机器"})
		return
	}
	if runner.Status != domain.RunnerStatusOnline {
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("执行机器 %s 当前离线", runner.Name)})
		return
	}
	if h.runnerControls == nil || h.engine == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "工作区控制通道不可用"})
		return
	}

	sandboxID := saved.SandboxProfileID
	if sandboxID != "" {
		if _, err := h.repo.ConversationSandbox(projectID, sandboxID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	// Reuse existing bound workspace if it already points to the same local path.
	if saved.WorkspaceRunID != "" {
		if existingRun, ok := h.repo.RunState(saved.WorkspaceRunID); ok &&
			existingRun.IsWorkspace() &&
			!domain.TerminalRunStatus(existingRun.Status) &&
			existingRun.ExecutionContext.ExecutionRunnerID == runner.ID &&
			(sandboxID == "" || existingRun.WorkflowSnapshot.SandboxProfileID == sandboxID) &&
			existingRun.ExecutionContext.LocalSourcePath == rawSource {
			if saved.Mode() != domain.AssistantModeWorkspace {
				_ = h.repo.SetAssistantRuntimeMode(owner, saved.ID, projectID, domain.AssistantModeWorkspace)
				saved, _ = h.repo.AssistantSession(owner, saved.ID)
			}
			c.JSON(http.StatusOK, saved)
			return
		}
	}

	resolvedPath := ""
	if rawSource != "" {
		checkCtx, cancelCheck := context.WithTimeout(c.Request.Context(), 8*time.Second)
		defer cancelCheck()
		resp, reqErr := h.runnerControls.requestWorkspace(checkCtx, runner.ID, domain.RunnerWorkspaceRequest{
			Operation: domain.RunnerWorkspaceOperationLocalSources,
			Path:      rawSource,
		})
		if reqErr != nil {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("无法连接执行机器 %s 读取目录", runner.Name)})
			return
		}
		if resp.Error != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": resp.Error})
			return
		}
		var sourceInfo domain.RunnerLocalSources
		if json.Unmarshal(resp.Payload, &sourceInfo) != nil || !sourceInfo.Selectable || strings.TrimSpace(sourceInfo.Path) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "所选路径不是可用的项目代码目录"})
			return
		}
		resolvedPath = strings.TrimSpace(sourceInfo.Path)
	} else if saved.WorkspaceRunID != "" || saved.RunID != "" || saved.Shared {
		c.JSON(http.StatusConflict, gin.H{"error": "请新建个人对话选择沙箱"})
		return
	}

	// Update draft project / runner binding if needed before allocating the workspace.
	needSaveConv := false
	if saved.ProjectID != projectID {
		saved.ProjectID = projectID
		needSaveConv = true
	}
	if saved.Execution().Pool != domain.ExecutionModeRunner || saved.Execution().RunnerID != runner.ID {
		if saved.ExecutionLocked() {
			c.JSON(http.StatusConflict, gin.H{"error": "会话已绑定其他执行环境，请新建对话以使用该本机目录"})
			return
		}
		saved.ExecutionTarget = &domain.AssistantExecutionTarget{Pool: domain.ExecutionModeRunner, RunnerID: runner.ID}
		needSaveConv = true
	}

	if sandboxID == "" {
		for _, sb := range h.repo.ConversationSandboxes(projectID) {
			if sb.Driver == domain.SandboxDriverNative {
				sandboxID = sb.ID
				break
			}
		}
	}
	if sandboxID == "" {
		autoID := projectID + "-native"
		if putErr := h.repo.PutSandbox(domain.SandboxProfile{
			ID:        autoID,
			ProjectID: projectID,
			Name:      "本地原生沙箱",
			Driver:    domain.SandboxDriverNative,
		}); putErr != nil {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("无法创建本地原生沙箱：%v", putErr)})
			return
		}
		sandboxID = autoID
	}
	if saved.SandboxProfileID != sandboxID {
		saved.SandboxProfileID = sandboxID
		needSaveConv = true
	}
	if needSaveConv {
		if err := saveAssistantConversation(h.repo, owner, saved); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
	}
	if err := h.repo.SetAssistantSessionSandbox(owner, saved.ID, sandboxID); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}

	previousRunID := saved.WorkspaceRunID
	title := "对话沙箱工作区"
	if resolvedPath != "" {
		title = "本地代码工作区：" + filepath.Base(resolvedPath)
	}
	run, startErr := h.engine.StartConversationWorkspace(title, domain.TelemetryContext{
		ProjectID:         projectID,
		ResponsibleUserID: user.ID,
		ExecutionPinned:   true,
		ExecutionMode:     domain.ExecutionModeRunner,
		ExecutionRunnerID: runner.ID,
		LocalSourcePath:   resolvedPath,
	}, sandboxID)
	if startErr != nil {
		c.JSON(http.StatusConflict, gin.H{"error": startErr.Error()})
		return
	}

	prepCtx, cancelPrep := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancelPrep()
	if _, prepErr := h.engine.EnsureWorkspaceReady(prepCtx, run.ID); prepErr != nil {
		_ = h.engine.Cancel(run.ID)
		_ = h.engine.ReleaseConversationWorkspace(run.ID)
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("初始化对话工作区失败：%v", prepErr)})
		return
	}

	if err := h.repo.SetAssistantSessionWorkspaceRun(owner, saved.ID, saved.ProjectID, run.ID, true); err != nil {
		_ = h.engine.Cancel(run.ID)
		_ = h.engine.ReleaseConversationWorkspace(run.ID)
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if err := h.repo.SetAssistantRuntimeMode(owner, saved.ID, projectID, domain.AssistantModeWorkspace); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if previousRunID != "" && previousRunID != run.ID {
		_ = h.engine.ReleaseConversationWorkspace(previousRunID)
	}

	updated, _ := h.repo.AssistantSession(owner, saved.ID)
	c.JSON(http.StatusOK, updated)
}
