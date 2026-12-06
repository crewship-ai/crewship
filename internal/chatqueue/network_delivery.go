package chatqueue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

var ErrNetworkContinuationUnavailable = errors.New("the network continuation is no longer available")

const NetworkContinuationUnavailableCode = "network_continuation_unavailable"

// VerifySavedNetworkContinuation fences an already-saved turn in the
// transaction that admits its new attempt after a deferred environment build.
// The original queue row was consumed when the transcript was saved.
func VerifySavedNetworkContinuation(ctx context.Context, tx *sql.Tx, id, crew, trigger string, expected *chataudience.Receipt) error {
	if id == "" || expected == nil || expected.Kind != "" {
		return ErrNetworkContinuationUnavailable
	}
	rows, err := tx.QueryContext(ctx, `SELECT o.wait_authority,
		o.chat_id=? AND o.agent_id=? AND q.crew_id=? AND q.state='active' AND o.wait_closed_reason IS NULL
		AND EXISTS (SELECT 1 FROM agents a JOIN crews c ON c.id=a.crew_id AND c.deleted_at IS NULL
			WHERE a.id=o.agent_id AND a.deleted_at IS NULL AND c.id=q.crew_id AND c.workspace_id=?)
		FROM crew_network_request_runs o JOIN crew_network_requests q ON q.id=o.request_id
		WHERE o.queued_message_id=?
		AND EXISTS (SELECT 1 FROM conversation_messages WHERE id=? AND session_id=? AND agent_id=? AND author_user_id=? AND role='user')
		AND NOT EXISTS (SELECT 1 FROM chat_queued_messages m WHERE m.id=o.queued_message_id)`,
		expected.ChatID, expected.AgentID, crew, expected.WorkspaceID, id, trigger, expected.ChatID, expected.AgentID, expected.UserID)
	if err != nil {
		return fmt.Errorf("read saved network continuation: %w", err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var raw sql.NullString
		var active bool
		if err := rows.Scan(&raw, &active); err != nil {
			return err
		}
		var stored chataudience.Receipt
		if !active || !raw.Valid || json.Unmarshal([]byte(raw.String), &stored) != nil || stored != *expected {
			return ErrNetworkContinuationUnavailable
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !found {
		return ErrNetworkContinuationUnavailable
	}
	live, err := chataudience.CaptureTrustedQuery(ctx, tx, expected.ChatID, expected.UserID, expected)
	if err != nil {
		return err
	}
	if live == nil {
		return ErrNetworkContinuationUnavailable
	}
	return nil
}

// ConsumeNetworkContinuation takes the writer lock and rechecks the original
// authority and every linked request. Commit only after the transcript is saved.
func ConsumeNetworkContinuation(ctx context.Context, tx *sql.Tx, id, chat, user, content string, expected *chataudience.Receipt) error {
	if expected == nil || expected.ChatID != chat || expected.UserID != user || expected.Kind != "" {
		return ErrNetworkContinuationUnavailable
	}
	var raw string
	err := tx.QueryRowContext(ctx, `DELETE FROM chat_queued_messages
		WHERE id=? AND chat_id=? AND user_id=? AND content=? AND state='starting'
		AND `+isNetworkContinuation+` AND `+networkRequestsActive+`
		AND NOT EXISTS (
			SELECT 1 FROM crew_network_request_runs o JOIN crew_network_requests q ON q.id=o.request_id
			WHERE o.queued_message_id=chat_queued_messages.id AND NOT EXISTS (
				SELECT 1 FROM agents a JOIN crews c ON c.id=a.crew_id AND c.deleted_at IS NULL
				WHERE a.id=? AND a.id=o.agent_id AND o.chat_id=? AND c.id=q.crew_id AND c.workspace_id=?
			)
		)
		RETURNING authority`, id, chat, user, content, expected.AgentID, chat, expected.WorkspaceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNetworkContinuationUnavailable
	}
	if err != nil {
		return fmt.Errorf("consume network continuation: %w", err)
	}
	var stored chataudience.Receipt
	if err := json.Unmarshal([]byte(raw), &stored); err != nil || stored != *expected {
		return ErrNetworkContinuationUnavailable
	}
	live, err := chataudience.CaptureTrustedQuery(ctx, tx, chat, user, &stored)
	if err != nil {
		return err
	}
	if live == nil {
		return ErrNetworkContinuationUnavailable
	}
	return nil
}

// RetireNetworkContinuation clears an unconsumed wait that can no longer run
// with its original authority. Keep its queue ID as the enqueue dedupe marker.
func (s *Store) RetireNetworkContinuation(ctx context.Context, chat, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE crew_network_request_runs SET wait_authority=NULL,
		wait_closed_reason=COALESCE(wait_closed_reason,'authority_changed')
		WHERE queued_message_id=? AND chat_id=?`, id, chat); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_queued_messages WHERE id=? AND chat_id=? AND `+isNetworkContinuation, id, chat); err != nil {
		return err
	}
	return tx.Commit()
}
