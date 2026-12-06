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
