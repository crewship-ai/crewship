package chatqueue

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Safe retry of a chat send (migrations/20261211121942_chat_send_acceptances.sql).
//
// A send that carries a client_message_id is accepted at most once per chat
// and sender. The acceptance record is written in the same transaction as the
// queue insert, or, for a send that runs at once, right before its human turn
// is saved, and it stays after the queue row is gone and across a restart.
// A retry with the same id is answered from the record and starts nothing.
//
// A send that runs at once holds a pending reservation while it is admitted
// (resolve, run slot, agent). That closes the window in which a concurrent
// copy of the same send could start beside it; the reservation becomes the
// acceptance when the turn is saved or queued, and is deleted when the send
// is refused before anything was saved.

// Acceptance states.
const (
	AcceptancePending  = "pending"
	AcceptanceAccepted = "accepted"
)

// AcceptanceRetention is the minimum time a client message ID stays
// reserved after acceptance. Nonterminal sends can outlive that window.
const AcceptanceRetention = 30 * 24 * time.Hour

// Acceptance is the record of one accepted (or pending) client message id.
type Acceptance struct {
	ChatID          string
	UserID          string
	ClientMessageID string
	State           string
	Reservation     string
	// QueuedItemID is the queue item the send was accepted as, if it was
	// queued. The item may be gone since (saved, or removed by its author).
	QueuedItemID string
	// QueuePosition is nil when the item is absent. Zero and negative
	// positions are valid when a message moves to the front.
	QueuePosition *int
	// MessageID is the saved human turn, once there is one.
	MessageID string
	CreatedAt time.Time
}

// AlreadyAcceptedError answers a send whose client message id this chat and
// sender already used. Nothing was added.
type AlreadyAcceptedError struct{ Acceptance Acceptance }

func (e *AlreadyAcceptedError) Error() string {
	return fmt.Sprintf("client message id %q was already accepted in chat %s", e.Acceptance.ClientMessageID, e.Acceptance.ChatID)
}

// ErrReservationLost: the reservation a send held is no longer pending (it
// was released, or the server restarted). The send must not go on.
var ErrReservationLost = errors.New("send reservation is no longer held")

// Read position in the same statement as message_id. DeleteSaved changes
// both atomically, so a retry sees either the queue item or the saved turn.
const acceptanceColumns = `chat_id, user_id, client_message_id, state, reservation, COALESCE(queued_item_id, ''), COALESCE(message_id, ''), created_at,
	(SELECT q.position FROM chat_queued_messages q
	 WHERE q.id = chat_send_acceptances.queued_item_id
	   AND q.chat_id = chat_send_acceptances.chat_id
	   AND q.user_id = chat_send_acceptances.user_id)`

func scanAcceptance(row interface{ Scan(...any) error }) (Acceptance, error) {
	var a Acceptance
	var created string
	if err := row.Scan(&a.ChatID, &a.UserID, &a.ClientMessageID, &a.State, &a.Reservation, &a.QueuedItemID, &a.MessageID, &created, &a.QueuePosition); err != nil {
		return Acceptance{}, err
	}
	a.CreatedAt = parseTime(created)
	return a, nil
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readAcceptance(ctx context.Context, q queryer, chatID, userID, clientMessageID string) (Acceptance, bool, error) {
	a, err := scanAcceptance(q.QueryRowContext(ctx, `SELECT `+acceptanceColumns+` FROM chat_send_acceptances
		WHERE chat_id = ? AND user_id = ? AND client_message_id = ?`, chatID, userID, clientMessageID))
	if errors.Is(err, sql.ErrNoRows) {
		return Acceptance{}, false, nil
	}
	if err != nil {
		return Acceptance{}, false, fmt.Errorf("read send acceptance: %w", err)
	}
	return a, true, nil
}

func validAcceptanceKey(chatID, userID, clientMessageID string) bool {
	return chatID != "" && userID != "" && clientMessageID != "" && len(clientMessageID) <= MaxClientMessageIDBytes
}

func newReservation() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate send reservation: %w", err)
	}
	return "sr_" + hex.EncodeToString(b), nil
}

// AcceptedSend returns the record of a client message id in a chat for one
// sender. found is false when the id is unknown (never sent, refused before
// anything was saved, or expired).
func (s *Store) AcceptedSend(ctx context.Context, chatID, userID, clientMessageID string) (Acceptance, bool, error) {
	if !validAcceptanceKey(chatID, userID, clientMessageID) {
		return Acceptance{}, false, ErrInvalid
	}
	return readAcceptance(ctx, s.db, chatID, userID, clientMessageID)
}

// ReserveSend claims a client message id for one send that is about to be
// admitted. On success it returns the reservation the send carries until it
// is accepted (AcceptReservedSend, or EnqueueItem with NewItem.Reservation)
// or refused (ReleaseSend). When the id is already taken — accepted, or
// pending for another send — it returns that record and no reservation.
// The insert is the uniqueness check: of two concurrent calls exactly one
// gets the reservation.
func (s *Store) ReserveSend(ctx context.Context, chatID, userID, clientMessageID string) (reservation string, existing Acceptance, err error) {
	if !validAcceptanceKey(chatID, userID, clientMessageID) {
		return "", Acceptance{}, ErrInvalid
	}
	token, err := newReservation()
	if err != nil {
		return "", Acceptance{}, err
	}
	now := formatTime(s.now())
	res, err := s.db.ExecContext(ctx, `INSERT INTO chat_send_acceptances
		(chat_id, user_id, client_message_id, state, reservation, created_at, updated_at)
		VALUES (?, ?, ?, 'pending', ?, ?, ?)
		ON CONFLICT(chat_id, user_id, client_message_id) DO NOTHING`,
		chatID, userID, clientMessageID, token, now, now)
	if err != nil {
		return "", Acceptance{}, fmt.Errorf("reserve send: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return token, Acceptance{}, nil
	}
	a, found, err := readAcceptance(ctx, s.db, chatID, userID, clientMessageID)
	if err != nil {
		return "", Acceptance{}, err
	}
	if !found {
		// Released between the insert and the read: the caller tries again.
		return "", Acceptance{}, nil
	}
	return "", a, nil
}

// AcceptReservedSend turns a pending reservation into the acceptance of a
// send that runs at once, naming its saved human turn.
// ErrReservationLost when the reservation is no longer pending.
func (s *Store) AcceptReservedSend(ctx context.Context, reservation, messageID string) error {
	if reservation == "" || messageID == "" {
		return ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, `UPDATE chat_send_acceptances
		SET state = 'accepted', message_id = ?, updated_at = ?
		WHERE reservation = ? AND state = 'pending'`, messageID, formatTime(s.now()), reservation)
	if err != nil {
		return fmt.Errorf("accept send: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrReservationLost
	}
	return nil
}

// PrepareDirectSend records the transcript ID without acknowledging the send.
func (s *Store) PrepareDirectSend(ctx context.Context, reservation, messageID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE chat_send_acceptances SET message_id = ?
		WHERE reservation = ? AND state = 'pending'`, messageID, reservation)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrReservationLost
	}
	return nil
}

// PreparedDirectSends lists unconfirmed sends whose transcript write may have landed.
func (s *Store) PreparedDirectSends(ctx context.Context) ([]Acceptance, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+acceptanceColumns+` FROM chat_send_acceptances
		WHERE state = 'pending' AND message_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sends []Acceptance
	for rows.Next() {
		send, err := scanAcceptance(rows)
		if err != nil {
			return nil, err
		}
		sends = append(sends, send)
	}
	return sends, rows.Err()
}

// DiscardPreparedDirectSend releases an unconfirmed send with no transcript.
func (s *Store) DiscardPreparedDirectSend(ctx context.Context, send Acceptance) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chat_send_acceptances
		WHERE reservation = ? AND state = 'pending' AND message_id = ?`, send.Reservation, send.MessageID)
	return err
}

// UnacceptReservedSend returns an acceptance made by AcceptReservedSend to
// pending, for a send whose human turn could not be saved after all. The
// send's ReleaseSend then deletes it.
func (s *Store) UnacceptReservedSend(ctx context.Context, reservation string) error {
	if reservation == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE chat_send_acceptances
		SET state = 'pending', message_id = NULL, updated_at = ?
		WHERE reservation = ? AND state = 'accepted' AND queued_item_id IS NULL`, formatTime(s.now()), reservation)
	if err != nil {
		return fmt.Errorf("undo send acceptance: %w", err)
	}
	return nil
}

// ReleaseSend deletes a reservation that was never accepted (the send was
// refused before anything was saved or queued), so the client may send the
// same id again. An accepted record is kept.
func (s *Store) ReleaseSend(ctx context.Context, reservation string) error {
	if reservation == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM chat_send_acceptances WHERE reservation = ? AND state = 'pending' AND message_id IS NULL`, reservation); err != nil {
		return fmt.Errorf("release send: %w", err)
	}
	return nil
}

// ReleasePendingSends releases reservations that never started a transcript write.
func (s *Store) ReleasePendingSends(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM chat_send_acceptances WHERE state = 'pending' AND message_id IS NULL`); err != nil {
		return fmt.Errorf("release pending sends: %w", err)
	}
	return nil
}

// ExpireAcceptedSends keeps pending admissions, queued or claimed rows,
// and saved turns still tracked by nonterminal work. The updated_at cutoff
// covers the handoff from the queue row to the ledger and legacy direct
// turns: a message saved today must not expire just because it waited for
// more than the retention window before being saved.
func ExpireAcceptedSends(ctx context.Context, db *sql.DB, before time.Time) (int64, error) {
	cutoff := formatTime(before)
	res, err := db.ExecContext(ctx, `DELETE FROM chat_send_acceptances
		WHERE state = 'accepted' AND created_at < ? AND updated_at < ?
		  AND NOT EXISTS (
		      SELECT 1 FROM chat_queued_messages q
		      WHERE q.id = chat_send_acceptances.queued_item_id)
		  AND NOT EXISTS (
		      SELECT 1 FROM chat_credential_waits c
		      WHERE c.chat_id = chat_send_acceptances.chat_id
		        AND c.message_id = chat_send_acceptances.message_id)
		  AND NOT EXISTS (
		      SELECT 1 FROM work_items w
		      WHERE w.session_id != '' AND w.session_id = chat_send_acceptances.chat_id
		        AND w.source = 'chat' AND w.source_ref = chat_send_acceptances.message_id
		        AND w.terminal_at IS NULL)`, cutoff, cutoff)
	if err != nil {
		return 0, fmt.Errorf("expire send acceptances: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteSaved removes a queued item once the send that ran it saved it as
// the transcript message messageID, and records that message on the item's
// acceptance, in one transaction: a retry of the item's client message id
// then answers the saved message.
func (s *Store) DeleteSaved(ctx context.Context, chatID, itemID, messageID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete saved queued message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if messageID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE chat_send_acceptances SET message_id = ?, updated_at = ?
			WHERE chat_id = ? AND queued_item_id = ? AND message_id IS NULL`, messageID, formatTime(s.now()), chatID, itemID); err != nil {
			return fmt.Errorf("record saved queued message: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_queued_messages WHERE id = ? AND chat_id = ?`, itemID, chatID); err != nil {
		return fmt.Errorf("delete queued message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete saved queued message: %w", err)
	}
	return nil
}
