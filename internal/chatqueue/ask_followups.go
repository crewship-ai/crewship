package chatqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Ask follow-up states (chat_ask_followups).
const (
	AskFollowupPending   = "pending"
	AskFollowupQueued    = "queued"
	AskFollowupDelivered = "delivered"
)

// AskFollowup is the next turn an answered ask_person question starts.
type AskFollowup struct {
	EscalationID string
	ChatID       string
	UserID       string
	Content      string
	State        string
	CreatedAt    time.Time
	// Authority: the answerer's chat authority receipt (JSON) captured when
	// the question was answered; the queued turn resumes on it.
	Authority string
}

// AddAskFollowup records the follow-up of one answered question. added is
// false when the question already has one (a repeated answer, a replay).
func (s *Store) AddAskFollowup(ctx context.Context, f AskFollowup) (added bool, err error) {
	return addAskFollowup(ctx, s.db, s.now(), f)
}

// AddAskFollowupTx is AddAskFollowup in the caller's transaction, for a
// follow-up that must exist exactly when what it follows is committed.
func AddAskFollowupTx(ctx context.Context, tx *sql.Tx, now time.Time, f AskFollowup) (added bool, err error) {
	return addAskFollowup(ctx, tx, now, f)
}

func addAskFollowup(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, at time.Time, f AskFollowup) (added bool, err error) {
	if f.EscalationID == "" || f.ChatID == "" || f.UserID == "" || strings.TrimSpace(f.Content) == "" || len(f.Content) > MaxContentBytes {
		return false, ErrInvalid
	}
	now := formatTime(at)
	res, err := db.ExecContext(ctx, `INSERT INTO chat_ask_followups (escalation_id, chat_id, user_id, content, state, created_at, updated_at, authority)
		VALUES (?, ?, ?, ?, 'pending', ?, ?, ?) ON CONFLICT(escalation_id) DO NOTHING`,
		f.EscalationID, f.ChatID, f.UserID, f.Content, now, now, f.Authority)
	if err != nil {
		return false, fmt.Errorf("add ask follow-up: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// MarkAskFollowupSent marks the pending follow-ups of a chat whose text was
// just sent by a client (the chat card delivered the answer itself).
func (s *Store) MarkAskFollowupSent(ctx context.Context, chatID, content string) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE chat_ask_followups SET state = 'delivered', updated_at = ? WHERE chat_id = ? AND content = ? AND state = 'pending'`,
		formatTime(s.now()), chatID, content)
	if err != nil {
		return 0, fmt.Errorf("mark ask follow-up sent: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// DueAskFollowups lists pending follow-ups created at or before cutoff whose
// retry time (after a failed attempt) has come.
func (s *Store) DueAskFollowups(ctx context.Context, cutoff time.Time, limit int) ([]AskFollowup, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT escalation_id, chat_id, user_id, content, state, created_at, authority FROM chat_ask_followups
		WHERE state = 'pending' AND created_at <= ? AND next_attempt_at <= ? ORDER BY next_attempt_at, created_at, escalation_id LIMIT ?`,
		formatTime(cutoff), formatTime(s.now()), limit)
	if err != nil {
		return nil, fmt.Errorf("list ask follow-ups: %w", err)
	}
	defer rows.Close()
	out := []AskFollowup{}
	for rows.Next() {
		var f AskFollowup
		var created string
		if err := rows.Scan(&f.EscalationID, &f.ChatID, &f.UserID, &f.Content, &f.State, &created, &f.Authority); err != nil {
			return nil, fmt.Errorf("list ask follow-ups: %w", err)
		}
		f.CreatedAt = parseTime(created)
		out = append(out, f)
	}
	return out, rows.Err()
}

// ClaimAskFollowup moves a pending follow-up to state (queued or delivered).
// Exactly one caller gets true for a row.
func (s *Store) ClaimAskFollowup(ctx context.Context, escalationID, state string) (bool, error) {
	if state != AskFollowupQueued && state != AskFollowupDelivered {
		return false, ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, `UPDATE chat_ask_followups SET state = ?, updated_at = ? WHERE escalation_id = ? AND state = 'pending'`,
		state, formatTime(s.now()), escalationID)
	if err != nil {
		return false, fmt.Errorf("claim ask follow-up: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// QueueAskFollowup puts a pending follow-up in its chat's queue in one
// transaction: the claim and the queue item commit together or not at all,
// so a failure leaves the follow-up pending with no item, never "queued"
// with none. When the chat's queue already holds the same text (the chat
// card's own send of this answer was queued while the asking run still
// streamed), the follow-up is marked delivered instead and nothing is added.
// claimed is false when another caller took it or it is no longer pending.
func (s *Store) QueueAskFollowup(ctx context.Context, f AskFollowup) (item Item, claimed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Item{}, false, fmt.Errorf("queue ask follow-up: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := s.now()
	var dup int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ? AND content = ?`, f.ChatID, f.Content).Scan(&dup); err != nil {
		return Item{}, false, fmt.Errorf("queue ask follow-up: %w", err)
	}
	state := AskFollowupQueued
	if dup > 0 {
		state = AskFollowupDelivered
	}
	res, err := tx.ExecContext(ctx, `UPDATE chat_ask_followups SET state = ?, updated_at = ? WHERE escalation_id = ? AND state = 'pending'`,
		state, formatTime(now), f.EscalationID)
	if err != nil {
		return Item{}, false, fmt.Errorf("claim ask follow-up: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Item{}, false, nil
	}
	if dup > 0 {
		return Item{}, true, tx.Commit()
	}
	id, err := insertQueued(ctx, tx, now, f.ChatID, f.UserID, f.Content, "[]", 0, f.Authority)
	if err != nil {
		return Item{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, false, fmt.Errorf("queue ask follow-up: %w", err)
	}
	item, err = s.Get(ctx, f.ChatID, id)
	return item, true, err
}

// askFollowupBackoff is the wait after the n-th failed attempt: 30 s
// doubling, capped at an hour.
func askFollowupBackoff(attempts int) time.Duration {
	d := 30 * time.Second
	for i := 1; i < attempts && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}

// DeferAskFollowup records a failed attempt on a pending follow-up and sets
// when the next one may run.
func (s *Store) DeferAskFollowup(ctx context.Context, escalationID string) error {
	var attempts int
	if err := s.db.QueryRowContext(ctx, `SELECT attempts FROM chat_ask_followups WHERE escalation_id = ?`, escalationID).Scan(&attempts); err != nil {
		return fmt.Errorf("defer ask follow-up: %w", err)
	}
	attempts++
	now := s.now()
	_, err := s.db.ExecContext(ctx, `UPDATE chat_ask_followups SET attempts = ?, next_attempt_at = ?, updated_at = ? WHERE escalation_id = ? AND state = 'pending'`,
		attempts, formatTime(now.Add(askFollowupBackoff(attempts))), formatTime(now), escalationID)
	if err != nil {
		return fmt.Errorf("defer ask follow-up: %w", err)
	}
	return nil
}

// ReleaseAskFollowup returns a claimed follow-up to pending (it could not be
// queued, e.g. the queue was full); a later sweep tries again.
func (s *Store) ReleaseAskFollowup(ctx context.Context, escalationID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_ask_followups SET state = 'pending', updated_at = ? WHERE escalation_id = ? AND state = 'queued'`,
		formatTime(s.now()), escalationID)
	if err != nil {
		return fmt.Errorf("release ask follow-up: %w", err)
	}
	return nil
}

// AskFollowupState returns the state of a question's follow-up, or "" when
// it has none.
func (s *Store) AskFollowupState(ctx context.Context, escalationID string) (string, error) {
	var state string
	err := s.db.QueryRowContext(ctx, `SELECT state FROM chat_ask_followups WHERE escalation_id = ?`, escalationID).Scan(&state)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("ask follow-up state: %w", err)
	}
	return state, nil
}
