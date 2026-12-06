package chatqueue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// QueueReadyNetworkRuns turns each explicitly parked, finished run into at most
// one new chat turn. The original sender's receipt fences queueing and dispatch.
func (s *Store) QueueReadyNetworkRuns(ctx context.Context) ([]string, error) {
	// End explicit waits when the ledger has finished the original attempt
	// unsuccessfully or moved on to another generation. Neither can be replayed.
	_, err := s.db.ExecContext(ctx, `UPDATE crew_network_request_runs AS o SET wait_authority=NULL,
        wait_closed_reason=(SELECT CASE WHEN i.generation<>t.generation THEN 'superseded' ELSE i.state END
            FROM work_attempts t JOIN work_items i ON i.id=t.work_id WHERE t.run_id=o.run_id)
        WHERE o.wait_authority IS NOT NULL AND o.queued_message_id IS NULL AND EXISTS (
            SELECT 1 FROM work_attempts t JOIN work_items i ON i.id=t.work_id WHERE t.run_id=o.run_id
            AND (i.generation<>t.generation OR i.state IN ('failed','expired','cancelled')))`)
	if err != nil {
		return nil, err
	}
	// Exclude full chats before applying the batch limit so they cannot keep
	// other chats out of every sweep. insertQueued rechecks capacity on write.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT origin.run_id FROM crew_network_request_runs origin
        JOIN crew_network_requests q ON q.id=origin.request_id AND q.state='active'
        JOIN work_attempts t ON t.run_id=origin.run_id AND t.ended_at IS NOT NULL
        JOIN work_items i ON i.id=t.work_id AND i.generation=t.generation AND i.state='succeeded'
        WHERE origin.wait_authority IS NOT NULL AND origin.queued_message_id IS NULL
        AND (SELECT COUNT(*) FROM chat_queued_messages m WHERE m.chat_id=origin.chat_id) < ?
        AND NOT EXISTS(SELECT 1 FROM crew_network_request_runs other JOIN crew_network_requests oq ON oq.id=other.request_id WHERE other.run_id=origin.run_id AND other.wait_authority IS NOT NULL AND oq.state<>'active')
        ORDER BY origin.run_id LIMIT 50`, MaxQueuedPerChat)
	if err != nil {
		return nil, err
	}
	var runs []string
	for rows.Next() {
		var run string
		if err := rows.Scan(&run); err != nil {
			rows.Close()
			return nil, err
		}
		runs = append(runs, run)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	// One run that cannot be continued must not hold back every other chat
	// (the order is fixed, so it would come first on every pass). A run whose
	// receipt no longer matches is closed; anything else is retried next pass.
	var queueErr error
	for _, run := range runs {
		err := s.queueNetworkRun(ctx, run)
		switch {
		case err == nil || errors.Is(err, ErrQueueFull):
		case errors.Is(err, ErrInvalid):
			if _, closeErr := s.db.ExecContext(ctx, `UPDATE crew_network_request_runs SET wait_authority=NULL,wait_closed_reason='invalid'
                WHERE run_id=? AND wait_authority IS NOT NULL AND queued_message_id IS NULL`, run); closeErr != nil {
				queueErr = errors.Join(queueErr, closeErr)
			}
		default:
			queueErr = errors.Join(queueErr, err)
		}
	}
	chats, err := s.nextNetworkWakeBatch(ctx)
	return chats, errors.Join(queueErr, err)
}

const networkWakeBatchSize = 50

// Keep scanning past chats with an in-flight run: their continuation stays
// queued even after a wake. On restart, scanning the same persisted rows
// from the beginning also recovers wakes lost between enqueue and dispatch.
func (s *Store) nextNetworkWakeBatch(ctx context.Context) ([]string, error) {
	s.networkWakeMu.Lock()
	defer s.networkWakeMu.Unlock()

	chats, err := s.networkWakeChatsAfter(ctx, s.networkWakeAfter)
	if err != nil {
		return nil, err
	}
	if len(chats) == 0 && s.networkWakeAfter != "" {
		// The prior page was full, but there are no remaining chats.
		chats, err = s.networkWakeChatsAfter(ctx, "")
		if err != nil {
			return nil, err
		}
	}
	s.networkWakeAfter = ""
	if len(chats) == networkWakeBatchSize {
		s.networkWakeAfter = chats[len(chats)-1]
	}
	return chats, nil
}

func (s *Store) networkWakeChatsAfter(ctx context.Context, after string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT chat_id FROM chat_queued_messages
		WHERE chat_id > ? AND state='queued' AND `+isNetworkContinuation+` AND `+networkRequestsActive+`
		ORDER BY chat_id LIMIT ?`, after, networkWakeBatchSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []string
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}

func (s *Store) queueNetworkRun(ctx context.Context, run string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw, user, chat string
	err = tx.QueryRowContext(ctx, `SELECT o.wait_authority,i.authorized_by_user_id,i.session_id FROM crew_network_request_runs o
        JOIN crew_network_requests q ON q.id=o.request_id AND q.state='active'
        JOIN work_attempts t ON t.run_id=o.run_id AND t.ended_at IS NOT NULL
        JOIN work_items i ON i.id=t.work_id AND i.generation=t.generation AND i.state='succeeded' AND i.source='chat' AND i.domain_kind='host_chat_turn' AND i.session_id=o.chat_id AND i.agent_id=o.agent_id AND i.crew_id=q.crew_id
        WHERE o.run_id=? AND o.wait_authority IS NOT NULL AND o.queued_message_id IS NULL
        AND NOT EXISTS(SELECT 1 FROM crew_network_request_runs o2 JOIN crew_network_requests q2 ON q2.id=o2.request_id WHERE o2.run_id=o.run_id AND o2.wait_authority IS NOT NULL AND q2.state<>'active')
        LIMIT 1`, run).Scan(&raw, &user, &chat)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var receipt chataudience.Receipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil || receipt.UserID != user || receipt.ChatID != chat {
		return ErrInvalid
	}
	live, err := chataudience.CaptureTrustedQuery(ctx, tx, chat, user, &receipt)
	if err != nil {
		return err
	}
	if live == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE crew_network_request_runs SET wait_authority=NULL,wait_closed_reason='authority_changed' WHERE run_id=?`, run); err != nil {
			return err
		}
		return tx.Commit()
	}
	// lib/network-continuation.ts shows this exact text as a notice.
	id, err := insertQueued(ctx, tx, s.now(), chat, user, "The requested network access is active. Continue the work that was waiting for it.", "[]", 0, raw)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE crew_network_request_runs SET queued_message_id=? WHERE run_id=? AND wait_authority IS NOT NULL AND queued_message_id IS NULL`, id, run); err != nil {
		return err
	}
	return tx.Commit()
}
