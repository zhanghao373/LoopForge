package domain

import (
	"fmt"
	"strings"
	"time"
)

const (
	CodeReviewPhaseAutoReviewing = "auto_reviewing"
	CodeReviewPhaseDeliberating  = "deliberating"
	CodeReviewPhaseFixing        = "fixing"
	CodeReviewPhaseCompleted     = "completed"
)

const (
	CodeReviewThreadOpen              = "open"
	CodeReviewThreadConfirmedFix      = "confirmed_fix"
	CodeReviewThreadFixing            = "fixing"
	CodeReviewThreadFixedPendingCheck = "fixed_pending_check"
	CodeReviewThreadResolved          = "resolved"
	CodeReviewThreadWontFix           = "wont_fix"
)

const (
	CodeReviewRoundRunning   = "running"
	CodeReviewRoundSucceeded = "succeeded"
	CodeReviewRoundFailed    = "failed"
	CodeReviewRoundCancelled = "cancelled"
)

const (
	CodeReviewAuthorHuman      = "human"
	CodeReviewAuthorAIReviewer = "ai_reviewer"
	CodeReviewAuthorAICoder    = "ai_coder"
	CodeReviewAuthorSystem     = "system"
)

const (
	CodeReviewSuggestNone       = ""
	CodeReviewSuggestConfirmFix = "confirm_fix"
	CodeReviewSuggestWontFix    = "wont_fix"
	CodeReviewSuggestResolve    = "resolve"
)

func ValidCodeReviewThreadStatus(status string) bool {
	switch status {
	case CodeReviewThreadOpen, CodeReviewThreadConfirmedFix, CodeReviewThreadFixing,
		CodeReviewThreadFixedPendingCheck, CodeReviewThreadResolved, CodeReviewThreadWontFix:
		return true
	default:
		return false
	}
}

type CodeReviewPassSummary struct {
	Engine    string    `json:"engine"`
	Model     string    `json:"model,omitempty"`
	Effort    string    `json:"effort,omitempty"`
	Origin    string    `json:"origin,omitempty"` // initial, cross_review
	Findings  int       `json:"findings"`
	Summary   string    `json:"summary,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type CodeReviewSession struct {
	ID             string                  `json:"id"`
	RunID          string                  `json:"runId"`
	NodeID         string                  `json:"nodeId"`
	Attempt        int                     `json:"attempt"`
	Phase          string                  `json:"phase"`
	CurrentRound   int                     `json:"currentRound"`
	ActiveRoundID  string                  `json:"activeRoundId,omitempty"`
	CrossReviewing bool                    `json:"crossReviewing,omitempty"`
	CrossReviewer  string                  `json:"crossReviewer,omitempty"`
	AutoVerifyFix  bool                    `json:"autoVerifyFix"`
	BaseTrees      map[string]string       `json:"baseTrees,omitempty"`
	InitialTrees   map[string]string       `json:"initialTrees,omitempty"`
	Summary        string                  `json:"summary,omitempty"`
	Passes         []CodeReviewPassSummary `json:"passes,omitempty"`
	CreatedAt      time.Time               `json:"createdAt"`
	UpdatedAt      time.Time               `json:"updatedAt"`
}

type CodeReviewRound struct {
	ID            string            `json:"id"`
	SessionID     string            `json:"sessionId"`
	RunID         string            `json:"runId"`
	NodeID        string            `json:"nodeId"`
	Number        int               `json:"number"`
	Status        string            `json:"status"`
	Executor      string            `json:"executor"`
	Model         string            `json:"model,omitempty"`
	Effort        string            `json:"effort,omitempty"`
	ReviewerModel string            `json:"reviewerModel,omitempty"`
	AutoVerify    bool              `json:"autoVerify"`
	ThreadIDs     []string          `json:"threadIds,omitempty"`
	Instruction   string            `json:"instruction,omitempty"`
	BeforeTrees   map[string]string `json:"beforeTrees,omitempty"`
	AfterTrees    map[string]string `json:"afterTrees,omitempty"`
	Summary       string            `json:"summary,omitempty"`
	Activity      string            `json:"activity,omitempty"`
	Error         string            `json:"error,omitempty"`
	StartedAt     time.Time         `json:"startedAt"`
	FinishedAt    time.Time         `json:"finishedAt,omitzero"`
}

type CodeReviewThread struct {
	ID             string              `json:"id"`
	SessionID      string              `json:"sessionId"`
	RunID          string              `json:"runId"`
	NodeID         string              `json:"nodeId"`
	Repository     string              `json:"repository,omitempty"`
	Path           string              `json:"path,omitempty"`
	Side           string              `json:"side,omitempty"` // RIGHT (default), LEFT
	StartLine      int                 `json:"startLine,omitempty"`
	EndLine        int                 `json:"endLine,omitempty"`
	AnchorSnippet  string              `json:"anchorSnippet,omitempty"`
	Severity       string              `json:"severity,omitempty"` // blocker, major, nit, question
	Origin         string              `json:"origin"`             // ai_review, human
	Status         string              `json:"status"`
	Arguing        bool                `json:"arguing,omitempty"`
	Title          string              `json:"title"`
	AgreedFix      string              `json:"agreedFix,omitempty"`
	WontFixReason  string              `json:"wontFixReason,omitempty"`
	LastFixedRound int                 `json:"lastFixedRound,omitempty"`
	Comments       []CodeReviewComment `json:"comments,omitempty"`
	CreatedAt      time.Time           `json:"createdAt"`
	UpdatedAt      time.Time           `json:"updatedAt"`
}

type CodeReviewComment struct {
	ID              string    `json:"id"`
	ThreadID        string    `json:"threadId"`
	SessionID       string    `json:"sessionId"`
	AuthorKind      string    `json:"authorKind"`
	UserID          int64     `json:"userId,omitempty"`
	AuthorName      string    `json:"authorName,omitempty"`
	Engine          string    `json:"engine,omitempty"`
	Model           string    `json:"model,omitempty"`
	Body            string    `json:"body"`
	SuggestedAction string    `json:"suggestedAction,omitempty"`
	SuggestedFix    string    `json:"suggestedFix,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

type CodeReviewCounts struct {
	Total             int `json:"total"`
	Open              int `json:"open"`
	ConfirmedFix      int `json:"confirmedFix"`
	Fixing            int `json:"fixing"`
	FixedPendingCheck int `json:"fixedPendingCheck"`
	Resolved          int `json:"resolved"`
	WontFix           int `json:"wontFix"`
	Rounds            int `json:"rounds"`
}

type CodeReviewOverview struct {
	Session         *CodeReviewSession `json:"session,omitempty"`
	Rounds          []CodeReviewRound  `json:"rounds"`
	Threads         []CodeReviewThread `json:"threads"`
	Counts          CodeReviewCounts   `json:"counts"`
	DefaultReviewer string             `json:"defaultReviewer,omitempty"`
	DefaultCoder    string             `json:"defaultCoder,omitempty"`
	UpstreamCoder   string             `json:"upstreamCoder,omitempty"`
	ReadyCLIs       []string           `json:"readyClis,omitempty"`
}

func SummarizeCodeReviewCounts(threads []CodeReviewThread, rounds []CodeReviewRound) CodeReviewCounts {
	var c CodeReviewCounts
	c.Total = len(threads)
	c.Rounds = len(rounds)
	for _, t := range threads {
		switch t.Status {
		case CodeReviewThreadOpen:
			c.Open++
		case CodeReviewThreadConfirmedFix:
			c.ConfirmedFix++
		case CodeReviewThreadFixing:
			c.Fixing++
		case CodeReviewThreadFixedPendingCheck:
			c.FixedPendingCheck++
		case CodeReviewThreadResolved:
			c.Resolved++
		case CodeReviewThreadWontFix:
			c.WontFix++
		}
	}
	return c
}

type CreateCodeReviewThreadRequest struct {
	Repository    string `json:"repository,omitempty"`
	Path          string `json:"path,omitempty"`
	Side          string `json:"side,omitempty"`
	StartLine     int    `json:"startLine,omitempty"`
	EndLine       int    `json:"endLine,omitempty"`
	AnchorSnippet string `json:"anchorSnippet,omitempty"`
	Severity      string `json:"severity,omitempty"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	Status        string `json:"status,omitempty"` // open or confirmed_fix
	AgreedFix     string `json:"agreedFix,omitempty"`
	AskReviewer   bool   `json:"askReviewer,omitempty"`
	ReviewerModel string `json:"reviewerModel,omitempty"`
	Effort        string `json:"effort,omitempty"`
}

type UpdateCodeReviewThreadRequest struct {
	Status        string  `json:"status,omitempty"`
	AgreedFix     *string `json:"agreedFix,omitempty"`
	WontFixReason *string `json:"wontFixReason,omitempty"`
	Title         *string `json:"title,omitempty"`
}

type ArgueCodeReviewThreadRequest struct {
	Body   string `json:"body"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

type StartCodeReviewRoundRequest struct {
	Model         string   `json:"model,omitempty"`
	Executor      string   `json:"executor,omitempty"`
	Effort        string   `json:"effort,omitempty"`
	ReviewerModel string   `json:"reviewerModel,omitempty"`
	ThreadIDs     []string `json:"threadIds,omitempty"`
	Instruction   string   `json:"instruction,omitempty"`
	AutoVerifyFix *bool    `json:"autoVerifyFix,omitempty"`
}

type CrossReviewCodeReviewRequest struct {
	Model    string `json:"model,omitempty"`
	Executor string `json:"executor,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Focus    string `json:"focus,omitempty"`
}

func FormatThreadLocation(t CodeReviewThread) string {
	loc := strings.TrimSpace(t.Path)
	if repo := strings.TrimSpace(t.Repository); repo != "" && repo != "workspace" && !strings.HasPrefix(loc, repo+"/") {
		if loc == "" {
			loc = repo
		} else {
			loc = repo + "/" + loc
		}
	}
	if loc == "" {
		return "全局评审"
	}
	if t.StartLine > 0 {
		if t.EndLine > t.StartLine {
			return fmt.Sprintf("%s#L%d-L%d", loc, t.StartLine, t.EndLine)
		}
		return fmt.Sprintf("%s#L%d", loc, t.StartLine)
	}
	return loc
}

// RenderCodeReviewArtifact synthesizes the canonical code-review.md summary
// published on Approve so downstream QA and delivery nodes see both applied
// fixes and explicitly dismissed (won't-fix) design decisions.
func RenderCodeReviewArtifact(session CodeReviewSession, rounds []CodeReviewRound, threads []CodeReviewThread, humanNote string) string {
	var b strings.Builder
	b.WriteString("# 代码评审与修订结论\n\n")
	if s := strings.TrimSpace(session.Summary); s != "" {
		b.WriteString("## 初审摘要\n\n")
		b.WriteString(s + "\n\n")
	}
	if note := strings.TrimSpace(humanNote); note != "" {
		b.WriteString("## 审核人验收说明\n\n")
		b.WriteString(note + "\n\n")
	}

	b.WriteString("## 修订轮次记录\n\n")
	if len(rounds) == 0 {
		b.WriteString("- 本次评审未触发代码修改轮次（初审及人工审查直接通过或手动微调）。\n\n")
	} else {
		for _, r := range rounds {
			engineLabel := r.Executor
			if r.Model != "" {
				engineLabel += " (" + r.Model + ")"
			}
			b.WriteString(fmt.Sprintf("- **Round #%d** [%s] · 执行器 `%s`", r.Number, r.Status, engineLabel))
			if s := strings.TrimSpace(r.Summary); s != "" {
				b.WriteString("：" + s)
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	var fixed, wontFix, openNotes []CodeReviewThread
	for _, t := range threads {
		switch t.Status {
		case CodeReviewThreadResolved, CodeReviewThreadFixedPendingCheck:
			if t.LastFixedRound > 0 || strings.TrimSpace(t.AgreedFix) != "" {
				fixed = append(fixed, t)
			} else {
				openNotes = append(openNotes, t)
			}
		case CodeReviewThreadWontFix:
			wontFix = append(wontFix, t)
		default:
			openNotes = append(openNotes, t)
		}
	}

	b.WriteString("## 已确认并处理的评审项\n\n")
	if len(fixed) == 0 {
		b.WriteString("- 无代码修改项。\n\n")
	} else {
		for _, t := range fixed {
			b.WriteString(fmt.Sprintf("- `%s` **%s**", FormatThreadLocation(t), t.Title))
			if fix := strings.TrimSpace(t.AgreedFix); fix != "" {
				b.WriteString(" — 修改方案：" + fix)
			}
			if t.LastFixedRound > 0 {
				b.WriteString(fmt.Sprintf("（Round #%d）", t.LastFixedRound))
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}

	b.WriteString("## 经讨论决定不修改的项（下游联调请遵循此共识，勿重复作为缺陷打回）\n\n")
	if len(wontFix) == 0 {
		b.WriteString("- 无。\n\n")
	} else {
		for _, t := range wontFix {
			reason := strings.TrimSpace(t.WontFixReason)
			if reason == "" && len(t.Comments) > 0 {
				reason = strings.TrimSpace(t.Comments[len(t.Comments)-1].Body)
			}
			if reason == "" {
				reason = "审核人确认保持现状"
			}
			b.WriteString(fmt.Sprintf("- `%s` **%s** — 决定不改原因：%s\n", FormatThreadLocation(t), t.Title, reason))
		}
		b.WriteString("\n")
	}

	if len(openNotes) > 0 {
		b.WriteString("## 其余审阅备注\n\n")
		for _, t := range openNotes {
			b.WriteString(fmt.Sprintf("- `%s` [%s] %s\n", FormatThreadLocation(t), t.Status, t.Title))
		}
		b.WriteString("\n")
	}
	return b.String()
}
