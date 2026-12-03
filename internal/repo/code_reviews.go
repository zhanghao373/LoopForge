package repo

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agentflow/internal/domain"

	"gorm.io/gorm"
)

var (
	ErrCodeReviewNotFound   = errors.New("代码评审会话不存在")
	ErrCodeReviewRoundBusy  = errors.New("当前已有正在执行的修改轮次，请等待完成或先取消")
	ErrCodeReviewNoFixItems = errors.New("当前没有「已确认待修改」的评审项")
)

// CodeReviewsRepo owns interactive PR-style code review sessions, rounds,
// line-anchored threads and comments for SOP code_review nodes.
type CodeReviewsRepo struct {
	*deps
}

func CodeReviewSessionID(runID, nodeID string, attempt int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", strings.TrimSpace(runID), strings.TrimSpace(nodeID), max(1, attempt))))
	return "crv-" + hex.EncodeToString(sum[:14])
}

func newCodeReviewEntityID(prefix string) string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func decodeCodeReviewSession(row codeReviewSessionRow) domain.CodeReviewSession {
	var s domain.CodeReviewSession
	_ = json.Unmarshal(row.Payload, &s)
	s.ID = row.ID
	s.RunID = row.RunID
	s.NodeID = row.NodeID
	s.Attempt = row.Attempt
	if row.Phase != "" {
		s.Phase = row.Phase
	}
	if row.Created != nil && s.CreatedAt.IsZero() {
		s.CreatedAt = *row.Created
	}
	if row.Updated != nil {
		s.UpdatedAt = *row.Updated
	}
	return s
}

func decodeCodeReviewRound(row codeReviewRoundRow) domain.CodeReviewRound {
	var rd domain.CodeReviewRound
	_ = json.Unmarshal(row.Payload, &rd)
	rd.ID = row.ID
	rd.SessionID = row.SessionID
	rd.RunID = row.RunID
	rd.NodeID = row.NodeID
	rd.Number = row.Number
	if row.Status != "" {
		rd.Status = row.Status
	}
	if row.Started != nil && rd.StartedAt.IsZero() {
		rd.StartedAt = *row.Started
	}
	if row.Finished != nil {
		rd.FinishedAt = *row.Finished
	}
	return rd
}

func decodeCodeReviewThread(row codeReviewThreadRow) domain.CodeReviewThread {
	var th domain.CodeReviewThread
	_ = json.Unmarshal(row.Payload, &th)
	th.ID = row.ID
	th.SessionID = row.SessionID
	th.RunID = row.RunID
	th.NodeID = row.NodeID
	if row.Status != "" {
		th.Status = row.Status
	}
	if row.Created != nil && th.CreatedAt.IsZero() {
		th.CreatedAt = *row.Created
	}
	if row.Updated != nil {
		th.UpdatedAt = *row.Updated
	}
	th.Comments = nil
	return th
}

func decodeCodeReviewComment(row codeReviewCommentRow) domain.CodeReviewComment {
	var c domain.CodeReviewComment
	_ = json.Unmarshal(row.Payload, &c)
	c.ID = row.ID
	c.ThreadID = row.ThreadID
	c.SessionID = row.SessionID
	if row.Created != nil && c.CreatedAt.IsZero() {
		c.CreatedAt = *row.Created
	}
	return c
}

func codeReviewSessionValues(s domain.CodeReviewSession) map[string]any {
	return map[string]any{
		"id":         s.ID,
		"run_id":     s.RunID,
		"node_id":    s.NodeID,
		"attempt":    s.Attempt,
		"phase":      s.Phase,
		"payload":    mustJSON(s),
		"created_at": timePtr(s.CreatedAt),
		"updated_at": timePtr(s.UpdatedAt),
	}
}

func codeReviewRoundValues(rd domain.CodeReviewRound) map[string]any {
	return map[string]any{
		"id":          rd.ID,
		"session_id":  rd.SessionID,
		"run_id":      rd.RunID,
		"node_id":     rd.NodeID,
		"number":      rd.Number,
		"status":      rd.Status,
		"payload":     mustJSON(rd),
		"started_at":  timePtr(rd.StartedAt),
		"finished_at": timePtr(rd.FinishedAt),
	}
}

func codeReviewThreadValues(th domain.CodeReviewThread) map[string]any {
	stored := th
	stored.Comments = nil
	return map[string]any{
		"id":         th.ID,
		"session_id": th.SessionID,
		"run_id":     th.RunID,
		"node_id":    th.NodeID,
		"status":     th.Status,
		"payload":    mustJSON(stored),
		"created_at": timePtr(th.CreatedAt),
		"updated_at": timePtr(th.UpdatedAt),
	}
}

func codeReviewCommentValues(c domain.CodeReviewComment) map[string]any {
	return map[string]any{
		"id":         c.ID,
		"thread_id":  c.ThreadID,
		"session_id": c.SessionID,
		"payload":    mustJSON(c),
		"created_at": timePtr(c.CreatedAt),
	}
}

func (r *CodeReviewsRepo) PutCodeReviewSession(s domain.CodeReviewSession) (domain.CodeReviewSession, error) {
	if s.Attempt <= 0 {
		s.Attempt = 1
	}
	if strings.TrimSpace(s.ID) == "" {
		s.ID = CodeReviewSessionID(s.RunID, s.NodeID, s.Attempt)
	}
	if strings.TrimSpace(s.Phase) == "" {
		s.Phase = domain.CodeReviewPhaseDeliberating
	}
	now := time.Now().UTC()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	s.UpdatedAt = now
	if err := upsert(r.DB, "code_review_sessions", codeReviewSessionValues(s)); err != nil {
		return domain.CodeReviewSession{}, err
	}
	return s, nil
}

func (r *CodeReviewsRepo) CodeReviewSessionByAttempt(runID, nodeID string, attempt int) (domain.CodeReviewSession, bool) {
	var row codeReviewSessionRow
	err := r.DB.Where("run_id = ? AND node_id = ? AND attempt = ?", strings.TrimSpace(runID), strings.TrimSpace(nodeID), max(1, attempt)).Take(&row).Error
	if err != nil {
		return domain.CodeReviewSession{}, false
	}
	return decodeCodeReviewSession(row), true
}

func (r *CodeReviewsRepo) LatestCodeReviewSession(runID, nodeID string) (domain.CodeReviewSession, bool) {
	var row codeReviewSessionRow
	err := r.DB.Where("run_id = ? AND node_id = ?", strings.TrimSpace(runID), strings.TrimSpace(nodeID)).
		Order("attempt DESC, updated_at DESC").
		Take(&row).Error
	if err != nil {
		return domain.CodeReviewSession{}, false
	}
	return decodeCodeReviewSession(row), true
}

func (r *CodeReviewsRepo) UpdateCodeReviewSession(id string, mutate func(*domain.CodeReviewSession) error) (domain.CodeReviewSession, error) {
	var out domain.CodeReviewSession
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var row codeReviewSessionRow
		if err := r.locking(tx).Where("id = ?", strings.TrimSpace(id)).Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrCodeReviewNotFound
			}
			return err
		}
		current := decodeCodeReviewSession(row)
		if err := mutate(&current); err != nil {
			return err
		}
		current.UpdatedAt = time.Now().UTC()
		if err := upsert(tx, "code_review_sessions", codeReviewSessionValues(current)); err != nil {
			return err
		}
		out = current
		return nil
	})
	return out, err
}

func (r *CodeReviewsRepo) CreateCodeReviewThread(th domain.CodeReviewThread, initialComments ...domain.CodeReviewComment) (domain.CodeReviewThread, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(th.ID) == "" {
		th.ID = newCodeReviewEntityID("crt")
	}
	if strings.TrimSpace(th.Side) == "" {
		th.Side = "RIGHT"
	}
	if !domain.ValidCodeReviewThreadStatus(th.Status) {
		th.Status = domain.CodeReviewThreadOpen
	}
	if th.CreatedAt.IsZero() {
		th.CreatedAt = now
	}
	th.UpdatedAt = now
	var savedComments []domain.CodeReviewComment
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		if err := upsert(tx, "code_review_threads", codeReviewThreadValues(th)); err != nil {
			return err
		}
		for i, c := range initialComments {
			if strings.TrimSpace(c.ID) == "" {
				c.ID = newCodeReviewEntityID("crc")
			}
			c.ThreadID = th.ID
			c.SessionID = th.SessionID
			if c.CreatedAt.IsZero() {
				c.CreatedAt = now.Add(time.Duration(i) * time.Millisecond)
			}
			if err := upsert(tx, "code_review_comments", codeReviewCommentValues(c)); err != nil {
				return err
			}
			savedComments = append(savedComments, c)
		}
		return nil
	})
	if err != nil {
		return domain.CodeReviewThread{}, err
	}
	th.Comments = savedComments
	return th, nil
}

func (r *CodeReviewsRepo) CodeReviewThread(threadID string) (domain.CodeReviewThread, bool) {
	var row codeReviewThreadRow
	if err := r.DB.Where("id = ?", strings.TrimSpace(threadID)).Take(&row).Error; err != nil {
		return domain.CodeReviewThread{}, false
	}
	th := decodeCodeReviewThread(row)
	var commentRows []codeReviewCommentRow
	_ = r.DB.Where("thread_id = ?", th.ID).Order("created_at ASC, id ASC").Find(&commentRows).Error
	th.Comments = make([]domain.CodeReviewComment, 0, len(commentRows))
	for _, cr := range commentRows {
		th.Comments = append(th.Comments, decodeCodeReviewComment(cr))
	}
	return th, true
}

func (r *CodeReviewsRepo) UpdateCodeReviewThread(threadID string, mutate func(*domain.CodeReviewThread) error) (domain.CodeReviewThread, error) {
	var updatedID string
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var row codeReviewThreadRow
		if err := r.locking(tx).Where("id = ?", strings.TrimSpace(threadID)).Take(&row).Error; err != nil {
			return err
		}
		th := decodeCodeReviewThread(row)
		if err := mutate(&th); err != nil {
			return err
		}
		if !domain.ValidCodeReviewThreadStatus(th.Status) {
			return fmt.Errorf("无效的评审线程状态 %q", th.Status)
		}
		th.UpdatedAt = time.Now().UTC()
		if err := upsert(tx, "code_review_threads", codeReviewThreadValues(th)); err != nil {
			return err
		}
		updatedID = th.ID
		return nil
	})
	if err != nil {
		return domain.CodeReviewThread{}, err
	}
	th, _ := r.CodeReviewThread(updatedID)
	return th, nil
}

func (r *CodeReviewsRepo) AppendCodeReviewComment(c domain.CodeReviewComment, updateThread func(*domain.CodeReviewThread)) (domain.CodeReviewComment, domain.CodeReviewThread, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(c.ID) == "" {
		c.ID = newCodeReviewEntityID("crc")
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var row codeReviewThreadRow
		if err := r.locking(tx).Where("id = ?", strings.TrimSpace(c.ThreadID)).Take(&row).Error; err != nil {
			return err
		}
		th := decodeCodeReviewThread(row)
		c.SessionID = th.SessionID
		if updateThread != nil {
			updateThread(&th)
		}
		th.UpdatedAt = now
		if err := upsert(tx, "code_review_comments", codeReviewCommentValues(c)); err != nil {
			return err
		}
		return upsert(tx, "code_review_threads", codeReviewThreadValues(th))
	})
	if err != nil {
		return domain.CodeReviewComment{}, domain.CodeReviewThread{}, err
	}
	th, _ := r.CodeReviewThread(c.ThreadID)
	return c, th, nil
}

func (r *CodeReviewsRepo) CodeReviewRound(roundID string) (domain.CodeReviewRound, bool) {
	var row codeReviewRoundRow
	if err := r.DB.Where("id = ?", strings.TrimSpace(roundID)).Take(&row).Error; err != nil {
		return domain.CodeReviewRound{}, false
	}
	return decodeCodeReviewRound(row), true
}

func (r *CodeReviewsRepo) UpdateCodeReviewRoundActivity(roundID, activity string) error {
	return r.DB.Transaction(func(tx *gorm.DB) error {
		var row codeReviewRoundRow
		if err := r.locking(tx).Where("id = ?", strings.TrimSpace(roundID)).Take(&row).Error; err != nil {
			return err
		}
		rd := decodeCodeReviewRound(row)
		if rd.Status != domain.CodeReviewRoundRunning {
			return nil
		}
		rd.Activity = strings.TrimSpace(activity)
		return upsert(tx, "code_review_rounds", codeReviewRoundValues(rd))
	})
}

// BeginCodeReviewRound atomically claims a new modification round on sessionID,
// ensuring at most one round runs at a time and marking selected confirmed_fix
// threads as fixing.
func (r *CodeReviewsRepo) BeginCodeReviewRound(sessionID string, proto domain.CodeReviewRound) (domain.CodeReviewRound, []domain.CodeReviewThread, error) {
	var created domain.CodeReviewRound
	var selected []domain.CodeReviewThread
	now := time.Now().UTC()
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var sRow codeReviewSessionRow
		if err := r.locking(tx).Where("id = ?", strings.TrimSpace(sessionID)).Take(&sRow).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrCodeReviewNotFound
			}
			return err
		}
		session := decodeCodeReviewSession(sRow)
		if session.Phase == domain.CodeReviewPhaseFixing || session.ActiveRoundID != "" {
			var active codeReviewRoundRow
			if err := tx.Where("id = ? AND status = ?", session.ActiveRoundID, domain.CodeReviewRoundRunning).Take(&active).Error; err == nil {
				return ErrCodeReviewRoundBusy
			}
		}

		var tRows []codeReviewThreadRow
		if err := r.locking(tx).Where("session_id = ?", session.ID).Order("created_at ASC, id ASC").Find(&tRows).Error; err != nil {
			return err
		}
		filter := map[string]bool{}
		for _, id := range proto.ThreadIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				filter[trimmed] = true
			}
		}
		var targetIDs []string
		for _, tRow := range tRows {
			th := decodeCodeReviewThread(tRow)
			if len(filter) > 0 {
				if !filter[th.ID] {
					continue
				}
				if th.Status != domain.CodeReviewThreadConfirmedFix && th.Status != domain.CodeReviewThreadOpen {
					continue
				}
			} else if th.Status != domain.CodeReviewThreadConfirmedFix {
				continue
			}
			th.Status = domain.CodeReviewThreadFixing
			th.UpdatedAt = now
			if err := upsert(tx, "code_review_threads", codeReviewThreadValues(th)); err != nil {
				return err
			}
			var cRows []codeReviewCommentRow
			_ = tx.Where("thread_id = ?", th.ID).Order("created_at ASC, id ASC").Find(&cRows).Error
			for _, cr := range cRows {
				th.Comments = append(th.Comments, decodeCodeReviewComment(cr))
			}
			targetIDs = append(targetIDs, th.ID)
			selected = append(selected, th)
		}
		if len(targetIDs) == 0 && strings.TrimSpace(proto.Instruction) == "" {
			return ErrCodeReviewNoFixItems
		}

		round := proto
		if strings.TrimSpace(round.ID) == "" {
			round.ID = newCodeReviewEntityID("crr")
		}
		round.SessionID = session.ID
		round.RunID = session.RunID
		round.NodeID = session.NodeID
		round.Number = session.CurrentRound + 1
		round.Status = domain.CodeReviewRoundRunning
		round.ThreadIDs = targetIDs
		round.StartedAt = now
		if err := upsert(tx, "code_review_rounds", codeReviewRoundValues(round)); err != nil {
			return err
		}

		session.CurrentRound = round.Number
		session.ActiveRoundID = round.ID
		session.Phase = domain.CodeReviewPhaseFixing
		session.AutoVerifyFix = round.AutoVerify
		session.UpdatedAt = now
		if err := upsert(tx, "code_review_sessions", codeReviewSessionValues(session)); err != nil {
			return err
		}
		created = round
		return nil
	})
	return created, selected, err
}

// FinishCodeReviewRound settles a modification round and releases the session's
// active round slot, applying per-thread status updates and optional comments.
func (r *CodeReviewsRepo) FinishCodeReviewRound(
	roundID string,
	mutateRound func(*domain.CodeReviewRound),
	mutateThread func(*domain.CodeReviewThread) *domain.CodeReviewComment,
) (domain.CodeReviewRound, error) {
	var settled domain.CodeReviewRound
	now := time.Now().UTC()
	err := r.DB.Transaction(func(tx *gorm.DB) error {
		var rRow codeReviewRoundRow
		if err := r.locking(tx).Where("id = ?", strings.TrimSpace(roundID)).Take(&rRow).Error; err != nil {
			return err
		}
		round := decodeCodeReviewRound(rRow)
		if mutateRound != nil {
			mutateRound(&round)
		}
		if round.FinishedAt.IsZero() {
			round.FinishedAt = now
		}
		if err := upsert(tx, "code_review_rounds", codeReviewRoundValues(round)); err != nil {
			return err
		}

		var sRow codeReviewSessionRow
		if err := r.locking(tx).Where("id = ?", round.SessionID).Take(&sRow).Error; err == nil {
			session := decodeCodeReviewSession(sRow)
			if session.ActiveRoundID == round.ID {
				session.ActiveRoundID = ""
				if session.Phase == domain.CodeReviewPhaseFixing {
					session.Phase = domain.CodeReviewPhaseDeliberating
				}
				session.UpdatedAt = now
				if err := upsert(tx, "code_review_sessions", codeReviewSessionValues(session)); err != nil {
					return err
				}
			}
		}

		if len(round.ThreadIDs) > 0 {
			var tRows []codeReviewThreadRow
			if err := r.locking(tx).Where("id IN ?", round.ThreadIDs).Find(&tRows).Error; err != nil {
				return err
			}
			for _, tRow := range tRows {
				th := decodeCodeReviewThread(tRow)
				var note *domain.CodeReviewComment
				if mutateThread != nil {
					note = mutateThread(&th)
				} else if th.Status == domain.CodeReviewThreadFixing {
					if round.Status == domain.CodeReviewRoundSucceeded {
						th.Status = domain.CodeReviewThreadFixedPendingCheck
						th.LastFixedRound = round.Number
					} else {
						th.Status = domain.CodeReviewThreadConfirmedFix
					}
				}
				th.UpdatedAt = now
				if err := upsert(tx, "code_review_threads", codeReviewThreadValues(th)); err != nil {
					return err
				}
				if note != nil && strings.TrimSpace(note.Body) != "" {
					c := *note
					if strings.TrimSpace(c.ID) == "" {
						c.ID = newCodeReviewEntityID("crc")
					}
					c.ThreadID = th.ID
					c.SessionID = th.SessionID
					if c.CreatedAt.IsZero() {
						c.CreatedAt = now
					}
					if err := upsert(tx, "code_review_comments", codeReviewCommentValues(c)); err != nil {
						return err
					}
				}
			}
		}
		settled = round
		return nil
	})
	return settled, err
}

func (r *CodeReviewsRepo) CodeReviewOverview(runID, nodeID string) (domain.CodeReviewOverview, bool) {
	session, ok := r.LatestCodeReviewSession(runID, nodeID)
	if !ok {
		return domain.CodeReviewOverview{}, false
	}
	return r.CodeReviewOverviewBySession(session), true
}

func (r *CodeReviewsRepo) CodeReviewOverviewBySession(session domain.CodeReviewSession) domain.CodeReviewOverview {
	var rRows []codeReviewRoundRow
	_ = r.DB.Where("session_id = ?", session.ID).Order("number ASC, started_at ASC").Find(&rRows).Error
	rounds := make([]domain.CodeReviewRound, 0, len(rRows))
	for _, rr := range rRows {
		rounds = append(rounds, decodeCodeReviewRound(rr))
	}

	var tRows []codeReviewThreadRow
	_ = r.DB.Where("session_id = ?", session.ID).Order("created_at ASC, id ASC").Find(&tRows).Error
	var cRows []codeReviewCommentRow
	_ = r.DB.Where("session_id = ?", session.ID).Order("created_at ASC, id ASC").Find(&cRows).Error
	byThread := make(map[string][]domain.CodeReviewComment, len(tRows))
	for _, cr := range cRows {
		c := decodeCodeReviewComment(cr)
		byThread[c.ThreadID] = append(byThread[c.ThreadID], c)
	}
	threads := make([]domain.CodeReviewThread, 0, len(tRows))
	for _, tr := range tRows {
		th := decodeCodeReviewThread(tr)
		th.Comments = byThread[th.ID]
		threads = append(threads, th)
	}
	return domain.CodeReviewOverview{
		Session: &session,
		Rounds:  rounds,
		Threads: threads,
		Counts:  domain.SummarizeCodeReviewCounts(threads, rounds),
	}
}
