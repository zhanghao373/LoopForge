package repo

import (
	"errors"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestCodeReviewSessionThreadsAndRoundsLifecycle(t *testing.T) {
	s, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	session, err := s.PutCodeReviewSession(domain.CodeReviewSession{
		RunID:         "run-cr-1",
		NodeID:        "code-review",
		Attempt:       1,
		Phase:         domain.CodeReviewPhaseDeliberating,
		AutoVerifyFix: true,
		BaseTrees:     map[string]string{"backend": "1111111"},
		InitialTrees:  map[string]string{"backend": "2222222"},
		Summary:       "初审发现 2 处问题",
	})
	if err != nil {
		t.Fatal(err)
	}

	t1, err := s.CreateCodeReviewThread(domain.CodeReviewThread{
		SessionID:  session.ID,
		RunID:      session.RunID,
		NodeID:     session.NodeID,
		Repository: "backend",
		Path:       "internal/service.go",
		StartLine:  28,
		EndLine:    31,
		Severity:   "major",
		Origin:     "ai_review",
		Status:     domain.CodeReviewThreadOpen,
		Title:      "缺少空指针防御",
		AgreedFix:  "在读取 user.ID 前判空并返回 401",
	}, domain.CodeReviewComment{
		AuthorKind: domain.CodeReviewAuthorAIReviewer,
		Engine:     "codex",
		Model:      "codex:gpt-5.4",
		Body:       "当未登录访问时 user 为 nil，直接解引用会 panic。",
	})
	if err != nil {
		t.Fatal(err)
	}

	t2, err := s.CreateCodeReviewThread(domain.CodeReviewThread{
		SessionID:  session.ID,
		RunID:      session.RunID,
		NodeID:     session.NodeID,
		Repository: "backend",
		Path:       "internal/router.go",
		StartLine:  12,
		Severity:   "nit",
		Origin:     "ai_review",
		Status:     domain.CodeReviewThreadOpen,
		Title:      "建议拆分抽象接口",
	}, domain.CodeReviewComment{
		AuthorKind: domain.CodeReviewAuthorAIReviewer,
		Engine:     "codex",
		Body:       "可以提取 RouterFactory 接口方便扩展。",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Argue on t2 -> decide won't fix; confirm t1 for fix.
	_, _, err = s.AppendCodeReviewComment(domain.CodeReviewComment{
		ThreadID:   t2.ID,
		AuthorKind: domain.CodeReviewAuthorHuman,
		UserID:     7,
		Body:       "当前只有一个实现，过度抽象反而增加维护负担，不改。",
	}, func(th *domain.CodeReviewThread) {
		th.Status = domain.CodeReviewThreadWontFix
		th.WontFixReason = "单实现无需提前抽象"
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.UpdateCodeReviewThread(t1.ID, func(th *domain.CodeReviewThread) error {
		th.Status = domain.CodeReviewThreadConfirmedFix
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Claim Round #1 with Claude Code.
	round1, selected, err := s.BeginCodeReviewRound(session.ID, domain.CodeReviewRound{
		Executor:    "claude-code",
		Model:       "claude-sonnet-4-6",
		AutoVerify:  true,
		BeforeTrees: map[string]string{"backend": "2222222"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if round1.Number != 1 || len(selected) != 1 || selected[0].ID != t1.ID {
		t.Fatalf("round1=%+v selected=%+v", round1, selected)
	}

	// Concurrent round claim while Round #1 is running must be rejected.
	if _, _, err := s.BeginCodeReviewRound(session.ID, domain.CodeReviewRound{Executor: "codex", Instruction: "extra"}); !errors.Is(err, ErrCodeReviewRoundBusy) {
		t.Fatalf("expected ErrCodeReviewRoundBusy, got %v", err)
	}

	settled, err := s.FinishCodeReviewRound(round1.ID, func(rd *domain.CodeReviewRound) {
		rd.Status = domain.CodeReviewRoundSucceeded
		rd.AfterTrees = map[string]string{"backend": "3333333"}
		rd.Summary = "已补充 user == nil 判空与单测"
	}, func(th *domain.CodeReviewThread) *domain.CodeReviewComment {
		th.Status = domain.CodeReviewThreadFixedPendingCheck
		th.LastFixedRound = 1
		return &domain.CodeReviewComment{
			AuthorKind: domain.CodeReviewAuthorAICoder,
			Engine:     "claude-code",
			Body:       "已在 service.go#L28 补充判空并新增单测。",
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if settled.Status != domain.CodeReviewRoundSucceeded {
		t.Fatalf("settled=%+v", settled)
	}

	overview, ok := s.CodeReviewOverview("run-cr-1", "code-review")
	if !ok {
		t.Fatal("expected overview")
	}
	if overview.Counts.Total != 2 || overview.Counts.FixedPendingCheck != 1 || overview.Counts.WontFix != 1 || overview.Counts.Rounds != 1 {
		t.Fatalf("counts=%+v", overview.Counts)
	}

	md := domain.RenderCodeReviewArtifact(*overview.Session, overview.Rounds, overview.Threads, "全部确认通过")
	for _, want := range []string{"Round #1", "claude-code", "缺少空指针防御", "单实现无需提前抽象", "全部确认通过"} {
		if !strings.Contains(md, want) {
			t.Fatalf("rendered markdown missing %q:\n%s", want, md)
		}
	}
}
