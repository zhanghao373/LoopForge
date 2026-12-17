package httpapi

import (
	"agentflow/internal/codexlogin"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"

	"github.com/gin-gonic/gin"
)

type usersHandlers struct {
	*deps
}

func (d *deps) publicUsers(c *gin.Context, users []domain.User) []domain.User {
	out := domain.PublicUsers(users)
	if actor, ok := d.requestUser(c.Request, true); ok && actor != nil && !actor.IsGuest {
		for i := range out {
			if out[i].ID == actor.ID {
				out[i].CodexSandboxConfigured = codexlogin.Available(actor.ID)
			}
		}
	}
	return out
}

func (h *usersHandlers) users(c *gin.Context) {
	if h.repo == nil {
		c.JSON(http.StatusOK, []domain.User{})
		return
	}
	c.JSON(http.StatusOK, h.publicUsers(c, h.repo.Users()))
}

func (h *usersHandlers) user(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "valid user id is required"})
		return
	}
	current, ok := h.requestUser(c.Request, false)
	if !ok || current.ID != id {
		c.JSON(http.StatusForbidden, map[string]string{"error": "只能配置当前登录用户的凭据"})
		return
	}
	var body repo.UserCredentialUpdate
	if !decode(c, &body) {
		return
	}
	if runtime.PersonalExecutorsOnly() && (body.CodeBuddyAPIKey != "" || body.CodeBuddyInternetEnvironment != nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "本机模式仅支持 Codex、Cursor CLI 和 Claude Code 的模型凭证"})
		return
	}
	if raw := body.CodeBuddyInternetEnvironment; raw != nil {
		environment, ok := domain.NormalizeCodeBuddyInternetEnvironment(*raw)
		if !ok {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "CodeBuddy 网络环境只能是国际站（留空）、国内站（internal）或 iOA（ioa）"})
			return
		}
		body.CodeBuddyInternetEnvironment = &environment
	}
	baseURLs := []*string{body.CodexBaseURL, body.ClaudeCodeBaseURL}
	for _, cred := range body.AgentCLICredentials {
		baseURLs = append(baseURLs, cred.BaseURL)
	}
	for _, raw := range baseURLs {
		if raw != nil && !validCLIBaseURL(*raw) {
			c.JSON(http.StatusBadRequest, map[string]string{"error": errInvalidCLIBaseURL})
			return
		}
	}
	saved, err := h.repo.UpdateUserCredentials(id, body)
	if err != nil {
		respond(c, err)
		return
	}
	c.JSON(http.StatusOK, domain.PublicUser(saved))
}

const errInvalidCLIBaseURL = "Base URL 必须为 HTTP(S) 服务地址，不能包含账号密码、查询参数或片段"

// validCLIBaseURL accepts an empty value (the CLI's official endpoint) or a
// plain HTTP(S) service address.
func validCLIBaseURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && len(raw) <= 2048
}

func (h *usersHandlers) platformAdmins(c *gin.Context) {
	if !h.isPlatformAdmin(c.Request) {
		c.JSON(http.StatusForbidden, map[string]string{"error": "只有平台管理员可以管理该名单"})
		return
	}
	if h.repo == nil {
		c.JSON(http.StatusOK, []repo.PlatformAdminRecord{})
		return
	}
	if c.Request.Method == http.MethodGet {
		c.JSON(http.StatusOK, h.repo.ListPlatformAdmins())
		return
	}
	var req struct {
		LoginName string `json:"loginName"`
		Role      string `json:"role"`
	}
	if !decode(c, &req) {
		return
	}
	login := strings.TrimSpace(req.LoginName)
	if login == "" {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "loginName is required"})
		return
	}
	role := strings.ToLower(strings.TrimSpace(req.Role))
	if role == "" || role == "none" || role == "revoke" {
		if err := h.repo.RevokePlatformAdmin(login); err != nil {
			respond(c, err)
			return
		}
		c.JSON(http.StatusOK, h.repo.ListPlatformAdmins())
		return
	}
	if role != domain.PlatformRoleAdmin {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "role 只支持 admin 或空（撤销）"})
		return
	}
	if _, err := h.repo.GrantPlatformAdmin(login); err != nil {
		respond(c, err)
		return
	}
	c.JSON(http.StatusOK, h.repo.ListPlatformAdmins())
}
