package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"time"

	"agentflow/internal/codexlogin"
	"github.com/gin-gonic/gin"
)

type codexLoginHandlers struct {
	*deps
	mu      sync.Mutex
	pending map[int64]*deviceLogin
}
type deviceLogin struct {
	cancel    context.CancelFunc
	challenge codexlogin.Challenge
	failed    bool
}

func (h *codexLoginHandlers) account(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	user, ok := h.requestUser(c.Request, false)
	if !ok || user == nil || user.IsGuest || user.ID <= 0 || c.GetHeader("Authorization") != "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请登录 LoopForge 后管理 Codex 沙箱认证"})
		return
	}
	if c.Request.Method != http.MethodGet {
		origin, err := url.Parse(c.GetHeader("Origin"))
		if err != nil || origin.Host != c.Request.Host || (origin.Scheme != "https" && origin.Scheme != "http") {
			c.JSON(http.StatusForbidden, gin.H{"error": "请求来源不允许"})
			return
		}
	}
	if !codexlogin.Enabled() {
		c.JSON(200, gin.H{"status": "disabled"})
		return
	}
	id := user.ID
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending == nil {
		h.pending = map[int64]*deviceLogin{}
	}
	job := h.pending[id]
	switch c.Request.Method {
	case http.MethodDelete:
		if job != nil {
			job.cancel()
			delete(h.pending, id)
		}
		if err := codexlogin.Logout(id); err != nil {
			c.JSON(500, gin.H{"error": "退出失败，请检查认证目录权限"})
			return
		}
		c.JSON(200, gin.H{"status": "signed_out"})
		return
	case http.MethodPost:
		if job == nil || job.failed {
			if codexlogin.Available(id) {
				c.JSON(200, gin.H{"status": "connected"})
				return
			}
			if len(h.pending) >= 16 && job == nil {
				c.JSON(429, gin.H{"error": "登录请求过多，请稍后重试"})
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			job = &deviceLogin{cancel: cancel}
			h.pending[id] = job
			go h.login(ctx, id, job)
		}
	}
	switch {
	case job != nil && job.failed:
		c.JSON(200, gin.H{"status": "failed"})
	case job != nil && job.challenge.Code != "":
		c.JSON(200, gin.H{"status": "pending", "challenge": job.challenge})
	case job != nil:
		c.JSON(200, gin.H{"status": "starting"})
	case codexlogin.Available(id):
		c.JSON(200, gin.H{"status": "connected"})
	default:
		c.JSON(200, gin.H{"status": "signed_out"})
	}
}

func (h *codexLoginHandlers) login(ctx context.Context, id int64, job *deviceLogin) {
	defer job.cancel()
	err := codexlogin.Login(ctx, id, func(ch codexlogin.Challenge) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.pending[id] == job {
			job.challenge = ch
		}
	}, func(commit func() error) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.pending[id] != job {
			return context.Canceled
		}
		if err := commit(); err != nil {
			return err
		}
		delete(h.pending, id)
		return nil
	})
	if err == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending[id] != job {
		return
	}
	job.failed = true
	job.challenge = codexlogin.Challenge{}
	time.AfterFunc(time.Minute, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.pending[id] == job {
			delete(h.pending, id)
		}
	})
}
