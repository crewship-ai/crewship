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
}

// AddAskFollowup records the follow-up of one answered question. added is
// false when the question already has one (a repeated answer, a replay).
func (s *Store) AddAskFollowup(ctx context.Context, f AskFollowup) (added bool, err error) {
	if f.EscalationID == "" || f.ChatID == "" || f.UserID == "" || strings.TrimSpace(f.Content) == "" || len(f.Content) > MaxContentBytes {
		return false, ErrInvalid
	}
	now := formatTime(s.now())
	res, err := s.db.ExecContext(ctx, `INSERT INTO chat_ask_followups (escalation_id, chat_id, user_id, content, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'pending', ?, ?) ON CONFLICT(escalation_id) DO NOTHING`,
		f.EscalationID, f.ChatID, f.UserID, f.Content, now, now)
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

// DueAskFollowups lists pending follow-ups created at or before cutoff.
func (s *Store) DueAskFollowups(ctx context.Context, cutoff time.Time, limit int) ([]AskFollowup, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT escalation_id, chat_id, user_id, content, state, created_at FROM chat_ask_followups
		WHERE state = 'pending' AND created_at <= ? ORDER BY created_at, escalation_id LIMIT ?`, formatTime(cutoff), limit)
	if err != nil {
		return nil, fmt.Errorf("list ask follow-ups: %w", err)
	}
	defer rows.Close()
	out := []AskFollowup{}
	for rows.Next() {
		var f AskFollowup
		var created string
		if err := rows.Scan(&f.EscalationID, &f.ChatID, &f.UserID, &f.Content, &f.State, &created); err != nil {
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
