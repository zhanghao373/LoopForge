package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"agentflow/internal/domain"

	"github.com/gin-gonic/gin"
)

func (h *assistantHandlers) approvalReviewConversation(c *gin.Context) {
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
	project := run.ExecutionContext.ProjectID
	if project == "" || !h.workbenchProjectAllowed(c, project, user.ID) || !h.projectWriterAllowed(c, project, user.ID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权编辑本次 SOP 审核"})
		return
	}
	var req domain.HumanDecision
	if !decodeLimit(c, &req, 16<<10) {
		return
	}
	if req.Expected == nil || req.Expected.Status != "waiting_approval" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请从待确认卡打开 AI 交互"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()
	review, err := h.engine.OpenApprovalReview(ctx, run.ID, req.NodeID, *req.Expected)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	session, err := h.repo.EnsureApprovalReviewSession(run, req.NodeID, review.SessionID, user.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建审核会话失败"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"sessionId": session.ID, "projectId": session.ProjectID})
}

func approvalReviewTurnContext(run domain.Run, session domain.AssistantSession) (string, error) {
	review := run.ActiveApprovalReview(session.ReviewNodeID, session.ID)
	if review == nil {
		return "", fmt.Errorf("本轮审核已结束或已变更，请从最新的审核卡打开 AI 交互")
	}
	text := "当前是 SOP 人工审核期间的工作区对话。按用户的指示分析仓库并使用原生文件工具直接修改下面列出的工作区产物。\n" +
		"这些路径相对于工作区根目录。原地保存，用户返回审核卡确认后，下游使用这些路径上的已保存内容。保留产物路径，禁止提交、推送、发布或改变 SOP 状态。\n"
	for _, file := range review.Files {
		if strings.HasPrefix(file.Path, "review-artifacts/") {
			return "", fmt.Errorf("请从审核卡重新打开 AI 交互，以继续编辑工作区产物")
		}
		text += fmt.Sprintf("- %q\n", file.Path)
	}
	return text, nil
}
