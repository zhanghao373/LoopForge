package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentflow/internal/auth"
	"agentflow/internal/domain"
	"agentflow/internal/repo"

	"github.com/gin-gonic/gin"
)

type codeReviewHandlers struct {
	*deps
}

func (h *codeReviewHandlers) authorize(c *gin.Context, write bool) (domain.Run, *auth.User, bool) {
	run, ok := h.repo.RunState(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "运行不存在"})
		return domain.Run{}, nil, false
	}
	user, hasUser := h.requestUser(c.Request, true)
	if authRequired() {
		if !hasUser || user == nil || user.ID <= 0 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "请先登录"})
			return domain.Run{}, nil, false
		}
		issueProject := ""
		if issue, found := h.repo.Issue(run.ExecutionContext.IssueID); found {
			issueProject = issue.ProjectID
		}
		projectID := domain.RunProjectID(run, issueProject)
		access := assistantHandlers{deps: h.deps}
		if projectID != "" && !access.workbenchProjectAllowed(c, projectID, user.ID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "无权访问该项目下的代码评审"})
			return domain.Run{}, nil, false
		}
		if write && !h.projectWriterAllowed(c, projectID, user.ID) {
			c.JSON(http.StatusForbidden, gin.H{"error": "无权操作该项目下的代码评审"})
			return domain.Run{}, nil, false
		}
	}
	return run, user, true
}

func actorIdentity(user *auth.User) (int64, string) {
	if user == nil {
		return 0, "审核人"
	}
	name := strings.TrimSpace(user.ChineseName)
	if name == "" {
		name = strings.TrimSpace(user.LoginName)
	}
	if name == "" {
		name = "审核人"
	}
	return user.ID, name
}

func (h *codeReviewHandlers) overview(c *gin.Context) {
	run, _, ok := h.authorize(c, false)
	if !ok {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	ctx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()
	data, err := h.engine.CodeReviewOverview(ctx, run.ID, nodeID)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, data)
}

func (h *codeReviewHandlers) diff(c *gin.Context) {
	run, _, ok := h.authorize(c, false)
	if !ok {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	mode := strings.TrimSpace(c.DefaultQuery("mode", "full"))
	roundNum, _ := strconv.Atoi(strings.TrimSpace(c.Query("round")))
	path := strings.TrimSpace(c.Query("path"))

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	patch, truncated, err := h.engine.CodeReviewDiff(ctx, run.ID, nodeID, mode, roundNum, path)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"diff":      patch,
		"truncated": truncated,
		"mode":      mode,
		"round":     roundNum,
	})
}

func (h *codeReviewHandlers) createThread(c *gin.Context) {
	run, user, ok := h.authorize(c, true)
	if !ok {
		return
	}
	var req domain.CreateCodeReviewThreadRequest
	if !decodeLimit(c, &req, 64<<10) {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	uid, uname := actorIdentity(user)
	timeout := 15 * time.Second
	if req.AskReviewer {
		// Return cleanly before cloud CLB / K8s Ingress 60s gateway timeouts;
		// the detached Reviewer turn continues in the background with th.Arguing=true.
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()
	th, err := h.engine.CreateCodeReviewThread(ctx, uid, uname, run.ID, nodeID, req)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, th)
}

func (h *codeReviewHandlers) updateThread(c *gin.Context) {
	run, _, ok := h.authorize(c, true)
	if !ok {
		return
	}
	var req domain.UpdateCodeReviewThreadRequest
	if !decodeLimit(c, &req, 32<<10) {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	threadID := strings.TrimSpace(c.Param("threadId"))
	th, err := h.engine.UpdateCodeReviewThread(run.ID, nodeID, threadID, req)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, th)
}

func (h *codeReviewHandlers) argueThread(c *gin.Context) {
	run, user, ok := h.authorize(c, true)
	if !ok {
		return
	}
	var req domain.ArgueCodeReviewThreadRequest
	if !decodeLimit(c, &req, 64<<10) {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	threadID := strings.TrimSpace(c.Param("threadId"))
	uid, uname := actorIdentity(user)
	// Return within 45s so cloud CLB / Nginx Ingress never cuts with 504;
	// if still running, th.Arguing=true lets the UI poll seamlessly.
	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	th, err := h.engine.ArgueCodeReviewThread(ctx, uid, uname, run.ID, nodeID, threadID, req)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, th)
}

func (h *codeReviewHandlers) startRound(c *gin.Context) {
	run, user, ok := h.authorize(c, true)
	if !ok {
		return
	}
	var req domain.StartCodeReviewRoundRequest
	if !decodeLimit(c, &req, 64<<10) {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	uid, _ := actorIdentity(user)
	round, err := h.engine.StartCodeReviewRound(uid, run.ID, nodeID, req)
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, repo.ErrCodeReviewNoFixItems) {
			status = http.StatusBadRequest
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, round)
}

func (h *codeReviewHandlers) cancelRound(c *gin.Context) {
	run, _, ok := h.authorize(c, true)
	if !ok {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	roundID := strings.TrimSpace(c.Param("roundId"))
	round, err := h.engine.CancelCodeReviewRound(run.ID, nodeID, roundID)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, round)
}

func (h *codeReviewHandlers) crossReview(c *gin.Context) {
	run, user, ok := h.authorize(c, true)
	if !ok {
		return
	}
	var req domain.CrossReviewCodeReviewRequest
	if !decodeLimit(c, &req, 32<<10) {
		return
	}
	nodeID := strings.TrimSpace(c.Param("nodeId"))
	uid, _ := actorIdentity(user)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	sess, err := h.engine.RunCrossReviewPass(ctx, uid, run.ID, nodeID, req)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, sess)
}
