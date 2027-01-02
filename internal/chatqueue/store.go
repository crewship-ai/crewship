// Package chatqueue stores chat messages that wait for their turn (Chat v5).
//
// Two kinds of waiting exist, each in its own table
// (migrations/20261202190547_chat_queued_messages.sql):
//
//   - queued messages (B4): sent while the agent was still answering in the
//     same chat. They are not in the transcript yet; the next one starts
//     automatically when the run ends, unless the queue was paused by a Stop,
//     a failed run, or a server restart.
//   - credential waits (B9): a message already saved in the transcript that
//     did not run because the agent had no model credential. It runs once
//     when a credential appears.
//
// The store only keeps state and enforces the state machine with single
// conditional statements, so two callers can never both claim one row. The
// chat bridge decides when to claim and runs the turn.
package chatqueue

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Item states.
const (
	StateQueued   = "queued"
	StatePaused   = "paused"
	StateStarting = "starting"
)

// MaxQueuedPerChat bounds one chat's queue. A person who sends more while
// the agent is busy is told the queue is full instead of filling the table.
const MaxQueuedPerChat = 20

// MaxContentBytes matches the table's CHECK.
const MaxContentBytes = 256 * 1024

var (
	// ErrNotFound: no such item in this chat (or no longer).
	ErrNotFound = errors.New("queued message not found")
	// ErrNotAuthor: only the person who wrote a queued message may remove
	// it or send it now.
	ErrNotAuthor = errors.New("only the author can change a queued message")
	// ErrQueueFull: the chat already holds MaxQueuedPerChat messages.
	ErrQueueFull = errors.New("the queue for this chat is full")
	// ErrInvalid: empty or oversized content, or a missing identity.
	ErrInvalid = errors.New("invalid queued message")
)

// Attachment is a file named in a queued message (display only; the content
// already names the path for the agent).
type Attachment struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// Item is one queued message.
type Item struct {
	ID          string       `json:"id"`
	ChatID      string       `json:"chat_id"`
	UserID      string       `json:"user_id"`
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments"`
	MaxTurns    int          `json:"-"`
	Position    int          `json:"position"`
	State       string       `json:"state"`
	CreatedAt   time.Time    `json:"created_at"`
	// NotRunReason says why a paused item did not start (see the
	// chat_queue_sender_authority migration); empty otherwise.
	NotRunReason string `json:"not_run_reason,omitempty"`
	// Authority is the author's chat authority receipt (JSON) the run
	// resumes on. Never sent to clients.
	Authority           string `json:"-"`
	NetworkContinuation bool   `json:"-"`
	// AgentID is set while the item waits for its agent to finish work in
	// another chat or run (the serial mailbox); empty otherwise.
	AgentID string `json:"-"`
	// ClientMessageID is the sender's own id for the message, if any.
	ClientMessageID string `json:"client_message_id,omitempty"`
}

// MaxClientMessageIDBytes bounds a sender's message id.
const MaxClientMessageIDBytes = 128

// Item not-run reasons.
const (
	NotRunAuthorityRevoked  = "authority_revoked"
	NotRunAuthorityRequired = "authority_required"
	NotRunAuthorBusy        = "author_busy"
)

// Wait is one saved message waiting for a model credential.
type Wait struct {
	ChatID    string    `json:"chat_id"`
	MessageID string    `json:"message_id"`
	UserID    string    `json:"user_id"`
	AgentID   string    `json:"agent_id"`
	Provider  string    `json:"provider,omitempty"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	// Reason is WaitPlace for a message that waits for a run place, "" for a
	// model credential.
	Reason string `json:"-"`
	// Authority: the sender's receipt (JSON), never sent to clients.
	Authority string `json:"-"`
}

// WaitPlace is the Wait.Reason of a message that waits for a free run place.
const WaitPlace = "place"

// Store is the SQLite-backed queue.
type Store struct {
	db  *sql.DB
	now func() time.Time

	networkWakeMu    sync.Mutex
	networkWakeAfter string
}

// NewStore wraps db.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: func() time.Time { return time.Now().UTC() }}
}

func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func parseTime(s string) time.Time {
	t, err := time.Parse("2006-01-02T15:04:05.000Z", s)
	if err != nil {
		t, _ = time.Parse(time.RFC3339Nano, s)
	}
	return t
}

func newID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate queue id: %w", err)
	}
	return "cq_" + hex.EncodeToString(b), nil
}

// Enqueue appends a message at the end of the chat's queue in state queued,
// without a sender authority (it will not run on its own).
func (s *Store) Enqueue(ctx context.Context, chatID, userID, content string, attachments []Attachment, maxTurns int) (Item, error) {
	return s.EnqueueWithAuthority(ctx, chatID, userID, content, attachments, maxTurns, "")
}

// EnqueueWithAuthority appends a message with the sender's authority receipt.
func (s *Store) EnqueueWithAuthority(ctx context.Context, chatID, userID, content string, attachments []Attachment, maxTurns int, authority string) (Item, error) {
	it, _, err := s.EnqueueItem(ctx, NewItem{ChatID: chatID, UserID: userID, Content: content, Attachments: attachments, MaxTurns: maxTurns, Authority: authority})
	return it, err
}

// NewItem is a message to append to a chat's queue.
type NewItem struct {
	// MailboxAgentID is set only when the agent is busy outside this chat.
	MailboxAgentID string
	ChatID         string
	UserID         string
	Content        string
	Attachments    []Attachment
	MaxTurns       int
	// Authority is the sender's chat authority receipt (JSON), or "".
	Authority string
	// ClientMessageID, when set, makes the enqueue idempotent for the chat
	// and sender: the send is recorded as accepted (chat_send_acceptances) in
	// the same transaction as the insert, and a send that repeats the id is
	// answered from that record instead of queuing a second copy.
	ClientMessageID string
	// Reservation is the pending reservation the send already holds for
	// ClientMessageID (ReserveSend). The insert turns it into the
	// acceptance; ErrReservationLost when it is no longer pending.
	Reservation string
}

// EnqueueItem appends n at the end of its chat's queue in state queued.
//
// With a ClientMessageID the send is accepted at most once per chat and
// sender. existed is true when the id is still queued in the chat: that
// item is returned and nothing is added. When the id was accepted before but
// its item is gone (claimed and saved, or removed), or another send holds it
// pending, the error is *AlreadyAcceptedError with the record, and nothing is
// added either.
func (s *Store) EnqueueItem(ctx context.Context, n NewItem) (it Item, existed bool, err error) {
	if n.ChatID == "" || n.UserID == "" || strings.TrimSpace(n.Content) == "" || len(n.Content) > MaxContentBytes || n.MaxTurns < 0 || len(n.ClientMessageID) > MaxClientMessageIDBytes {
		return Item{}, false, ErrInvalid
	}
	if n.Reservation != "" && n.ClientMessageID == "" {
		return Item{}, false, ErrInvalid
	}
	attachments := n.Attachments
	if attachments == nil {
		attachments = []Attachment{}
	}
	rawAttachments, err := json.Marshal(attachments)
	if err != nil {
		return Item{}, false, fmt.Errorf("encode attachments: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Item{}, false, fmt.Errorf("enqueue chat message: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := formatTime(s.now())
	if n.ClientMessageID != "" && n.Reservation == "" {
		// The insert is the uniqueness check, so of two concurrent sends
		// with the same id exactly one is accepted.
		res, err := tx.ExecContext(ctx, `INSERT INTO chat_send_acceptances
			(chat_id, user_id, client_message_id, state, created_at, updated_at)
			VALUES (?, ?, ?, 'accepted', ?, ?)
			ON CONFLICT(chat_id, user_id, client_message_id) DO NOTHING`,
			n.ChatID, n.UserID, n.ClientMessageID, now, now)
		if err != nil {
			return Item{}, false, fmt.Errorf("accept queued send: %w", err)
		}
		if affected, _ := res.RowsAffected(); affected != 1 {
			a, found, err := readAcceptance(ctx, tx, n.ChatID, n.UserID, n.ClientMessageID)
			if err != nil {
				return Item{}, false, err
			}
			if !found {
				return Item{}, false, fmt.Errorf("accept queued send: record vanished")
			}
			return answerAccepted(ctx, tx, a)
		}
	}
	id, err := insertQueuedItem(ctx, tx, s.now(), n.ChatID, n.UserID, n.Content, string(rawAttachments), n.MaxTurns, n.Authority, n.ClientMessageID, n.MailboxAgentID)
	if err != nil && n.ClientMessageID != "" && isUniqueViolation(err) {
		// The id is still queued, but its acceptance expired: answer the item.
		if it, found, ferr := byClientMessageID(ctx, tx, n.ChatID, n.UserID, n.ClientMessageID); ferr != nil || found {
			return it, found, ferr
		}
	}
	if err != nil {
		return Item{}, false, err
	}
	if n.MailboxAgentID != "" {
		// Transfer earlier items in this chat in the same commit as the new row.
		if err := markAgentWait(ctx, tx, n.ChatID, n.MailboxAgentID, now); err != nil {
			return Item{}, false, err
		}
	}
	if n.ClientMessageID != "" {
		res, err := tx.ExecContext(ctx, `UPDATE chat_send_acceptances
			SET state = 'accepted', queued_item_id = ?, updated_at = ?
			WHERE chat_id = ? AND user_id = ? AND client_message_id = ?
			  AND ((? = '' AND state = 'accepted' AND queued_item_id IS NULL) OR (? <> '' AND reservation = ? AND state = 'pending'))`,
			id, now, n.ChatID, n.UserID, n.ClientMessageID, n.Reservation, n.Reservation, n.Reservation)
		if err != nil {
			return Item{}, false, fmt.Errorf("accept queued send: %w", err)
		}
		if affected, _ := res.RowsAffected(); affected != 1 {
			return Item{}, false, ErrReservationLost
		}
	}
	// A consumer can claim and save the item as soon as we commit.
	it, err = getItem(ctx, tx, n.ChatID, id)
	if err != nil {
		return Item{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, false, fmt.Errorf("enqueue chat message: %w", err)
	}
	return it, false, nil
}

// answerAccepted answers a send whose id is already recorded: the item, when
// it still waits in the queue, or the record itself.
func answerAccepted(ctx context.Context, tx *sql.Tx, a Acceptance) (Item, bool, error) {
	if a.State == AcceptanceAccepted && a.QueuePosition != nil && a.MessageID == "" {
		it, err := getItem(ctx, tx, a.ChatID, a.QueuedItemID)
		return it, err == nil, err
	}
	return Item{}, false, &AlreadyAcceptedError{Acceptance: a}
}

// ByClientMessageID finds the chat's item that a sender queued under its own
// message id. found is false when no such item is in the queue (never
// queued, already saved as a transcript message, or removed). Another
// sender's item with the same id is not this sender's.
func (s *Store) ByClientMessageID(ctx context.Context, chatID, userID, clientMessageID string) (it Item, found bool, err error) {
	if chatID == "" || userID == "" || clientMessageID == "" || len(clientMessageID) > MaxClientMessageIDBytes {
		return Item{}, false, ErrInvalid
	}
	return byClientMessageID(ctx, s.db, chatID, userID, clientMessageID)
}

// byClientMessageID finds the chat's item carrying a sender's message id.
func byClientMessageID(ctx context.Context, q queryer, chatID, userID, clientMessageID string) (Item, bool, error) {
	it, err := scanItem(q.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM chat_queued_messages WHERE chat_id = ? AND user_id = ? AND client_message_id = ?`, chatID, userID, clientMessageID))
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, false, nil
	}
	if err != nil {
		return Item{}, false, fmt.Errorf("find queued message by client id: %w", err)
	}
	return it, true, nil
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertQueued appends one queued item. One statement: the count, the
// position and the insert cannot race a concurrent enqueue into a duplicate
// position or past the cap.
func insertQueued(ctx context.Context, ex execer, now time.Time, chatID, userID, content, rawAttachments string, maxTurns int, authority string) (string, error) {
	return insertQueuedItem(ctx, ex, now, chatID, userID, content, rawAttachments, maxTurns, authority, "", "")
}

func insertQueuedItem(ctx context.Context, ex execer, now time.Time, chatID, userID, content, rawAttachments string, maxTurns int, authority, clientMessageID, mailboxAgentID string) (string, error) {
	id, err := newID()
	if err != nil {
		return "", err
	}
	var clientID sql.NullString
	if clientMessageID != "" {
		clientID = sql.NullString{String: clientMessageID, Valid: true}
	}
	res, err := ex.ExecContext(ctx, `INSERT INTO chat_queued_messages
		(id, chat_id, user_id, content, attachments, max_turns, position, state, created_at, updated_at, authority, client_message_id, agent_id)
		SELECT ?, ?, ?, ?, ?, ?, COALESCE((SELECT MAX(position) FROM chat_queued_messages WHERE chat_id = ?), 0) + 1, 'queued', ?, ?, ?, ?, ?
		WHERE (SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ?) < ?`,
		id, chatID, userID, content, rawAttachments, maxTurns, chatID, formatTime(now), formatTime(now), authority, clientID, mailboxAgentID, chatID, MaxQueuedPerChat)
	if err != nil {
		return "", fmt.Errorf("enqueue chat message: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrQueueFull
	}
	return id, nil
}

const itemColumns = `id, chat_id, user_id, content, attachments, max_turns, position, state, created_at, not_run_reason, authority, agent_id, COALESCE(client_message_id, ''),` + isNetworkContinuation

func scanItem(row interface{ Scan(...any) error }) (Item, error) {
	var it Item
	var rawAttachments, created string
	if err := row.Scan(&it.ID, &it.ChatID, &it.UserID, &it.Content, &rawAttachments, &it.MaxTurns, &it.Position, &it.State, &created, &it.NotRunReason, &it.Authority, &it.AgentID, &it.ClientMessageID, &it.NetworkContinuation); err != nil {
		return Item{}, err
	}
	if json.Unmarshal([]byte(rawAttachments), &it.Attachments) != nil || it.Attachments == nil {
		it.Attachments = []Attachment{}
	}
	it.CreatedAt = parseTime(created)
	return it, nil
}

// Get returns one item of a chat.
func (s *Store) Get(ctx context.Context, chatID, id string) (Item, error) {
	return getItem(ctx, s.db, chatID, id)
}

func getItem(ctx context.Context, q queryer, chatID, id string) (Item, error) {
	it, err := scanItem(q.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM chat_queued_messages WHERE chat_id = ? AND id = ?`, chatID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, fmt.Errorf("get queued message: %w", err)
	}
	return it, nil
}

// List returns a chat's queue in run order.
func (s *Store) List(ctx context.Context, chatID string) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+itemColumns+` FROM chat_queued_messages WHERE chat_id = ? ORDER BY position, created_at, id`, chatID)
	if err != nil {
		return nil, fmt.Errorf("list queued messages: %w", err)
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("list queued messages: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list queued messages: %w", err)
	}
	return items, nil
}

const isNetworkContinuation = `EXISTS (
	SELECT 1 FROM crew_network_request_runs o WHERE o.queued_message_id=chat_queued_messages.id
)`

// Use the same policy predicate for wake, claim and transcript admission.
const networkRequestsActive = `NOT EXISTS (
	SELECT 1 FROM crew_network_request_runs o JOIN crew_network_requests q ON q.id=o.request_id
	WHERE o.queued_message_id=chat_queued_messages.id AND (q.state<>'active' OR o.wait_authority IS NULL)
)`

// chatMayStart holds a chat's queue while one of its items is already
// starting (one item at a time, so the chat keeps its order) or while one
// of its saved messages waits for a model credential (that message goes
// first; the items behind it stay queued, not paused).
const chatMayStart = `NOT EXISTS (
	SELECT 1 FROM chat_queued_messages s WHERE s.chat_id = chat_queued_messages.chat_id AND s.state = 'starting'
) AND NOT EXISTS (
	SELECT 1 FROM chat_credential_waits w WHERE w.chat_id = chat_queued_messages.chat_id
)`

// ClaimNext moves the first queued item of a chat to starting and returns
// it. ok is false when nothing is queued (paused items are never claimed),
// when another item of the chat is starting, or when a message of the chat
// waits for a model credential. The conditional update is the claim: a
// concurrent caller that picked the same row, or claimed another row of the
// chat first, affects zero rows. A caller that runs out of time or goes away
// after the update claims nothing: it would otherwise leave a starting item
// that nobody runs, which holds the chat's queue.
func (s *Store) ClaimNext(ctx context.Context, chatID string) (Item, bool, error) {
	for range 4 {
		var id string
		err := s.db.QueryRowContext(ctx, `SELECT id FROM chat_queued_messages WHERE chat_id = ? AND state = 'queued' AND `+networkRequestsActive+` AND `+chatMayStart+` ORDER BY position, created_at, id LIMIT 1`, chatID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return Item{}, false, nil
		}
		if err != nil {
			return Item{}, false, fmt.Errorf("claim queued message: %w", err)
		}
		it, ok, err := s.claim(ctx, chatID, id)
		if err != nil {
			return Item{}, false, fmt.Errorf("claim queued message: %w", err)
		}
		if ok {
			return it, true, nil
		}
	}
	return Item{}, false, nil
}

// claim moves one queued item to starting and reads it, both or neither.
func (s *Store) claim(ctx context.Context, chatID, id string) (Item, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Item{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE chat_queued_messages SET state = 'starting', updated_at = ? WHERE id = ? AND chat_id = ? AND state = 'queued' AND `+networkRequestsActive+` AND `+chatMayStart, formatTime(s.now()), id, chatID)
	if err != nil {
		return Item{}, false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Item{}, false, nil
	}
	it, err := getItem(ctx, tx, chatID, id)
	if err != nil {
		return Item{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, false, err
	}
	return it, true, nil
}

// Release returns a starting item to state (queued or paused), keeping its
// position, when the send it was handed to did not save it.
func (s *Store) Release(ctx context.Context, chatID, id, state string) error {
	if state != StateQueued && state != StatePaused {
		return ErrInvalid
	}
	_, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET state = ?, updated_at = ? WHERE id = ? AND chat_id = ? AND state = 'starting'`, state, formatTime(s.now()), id, chatID)
	if err != nil {
		return fmt.Errorf("release queued message: %w", err)
	}
	return nil
}

// Delete removes an item regardless of author (the server's own bookkeeping
// once the item became a transcript message). Deleting a missing row is not
// an error.
func (s *Store) Delete(ctx context.Context, chatID, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM chat_queued_messages WHERE id = ? AND chat_id = ?`, id, chatID); err != nil {
		return fmt.Errorf("delete queued message: %w", err)
	}
	return nil
}

// Remove deletes an item on behalf of its author. A starting item is
// already on its way into the transcript and cannot be removed.
func (s *Store) Remove(ctx context.Context, chatID, id, userID string) error {
	it, err := s.Get(ctx, chatID, id)
	if err != nil {
		return err
	}
	if it.UserID != userID {
		return ErrNotAuthor
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM chat_queued_messages WHERE id = ? AND chat_id = ? AND user_id = ? AND state IN ('queued', 'paused')`, id, chatID, userID)
	if err != nil {
		return fmt.Errorf("remove queued message: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// Promote moves an item of its author to the front of the queue in state
// queued ("Send now"). It returns the updated item.
func (s *Store) Promote(ctx context.Context, chatID, id, userID string) (Item, error) {
	return s.PromoteWithAuthority(ctx, chatID, id, userID, "")
}

// PromoteWithAuthority is Promote with the author's current authority
// receipt: a non-empty one replaces the stored receipt. It clears any
// not-run reason.
func (s *Store) PromoteWithAuthority(ctx context.Context, chatID, id, userID, authority string) (Item, error) {
	it, err := s.Get(ctx, chatID, id)
	if err != nil {
		return Item{}, err
	}
	if it.UserID != userID {
		return Item{}, ErrNotAuthor
	}
	res, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages
		SET state = 'queued', updated_at = ?, not_run_reason = '',
		    authority = CASE WHEN ? <> '' AND NOT `+isNetworkContinuation+` THEN ? ELSE authority END,
		    position = COALESCE((SELECT MIN(position) FROM chat_queued_messages WHERE chat_id = ?), 1) - 1
		WHERE id = ? AND chat_id = ? AND user_id = ? AND state IN ('queued', 'paused')`,
		formatTime(s.now()), authority, authority, chatID, id, chatID, userID)
	if err != nil {
		return Item{}, fmt.Errorf("promote queued message: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Item{}, ErrNotFound
	}
	return s.Get(ctx, chatID, id)
}

// Refuse returns a starting item to paused with the reason it did not run.
func (s *Store) Refuse(ctx context.Context, chatID, id, reason string) error {
	if reason == "" {
		return ErrInvalid
	}
	_, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET state = 'paused', not_run_reason = ?, updated_at = ? WHERE id = ? AND chat_id = ? AND state = 'starting'`,
		reason, formatTime(s.now()), id, chatID)
	if err != nil {
		return fmt.Errorf("refuse queued message: %w", err)
	}
	return nil
}

// PauseChat sets every queued item of a chat to paused (Stop, failed run).
func (s *Store) PauseChat(ctx context.Context, chatID string) (int, error) {
	return s.PauseChatExcept(ctx, chatID, nil)
}

// PauseChatExcept is PauseChat that leaves the items in keep as they are.
func (s *Store) PauseChatExcept(ctx context.Context, chatID string, keep []string) (int, error) {
	args := []any{formatTime(s.now()), chatID}
	for _, id := range keep {
		args = append(args, id)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET state = 'paused', updated_at = ? WHERE chat_id = ? AND state = 'queued' AND id NOT IN (`+strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",")+`)`, args...)
	if err != nil {
		return 0, fmt.Errorf("pause chat queue: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// PauseAuthor pauses one person's queued items of a chat; those of others stay.
func (s *Store) PauseAuthor(ctx context.Context, chatID, userID string) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET state = 'paused', updated_at = ? WHERE chat_id = ? AND user_id = ? AND state = 'queued'`, formatTime(s.now()), chatID, userID)
	if err != nil {
		return 0, fmt.Errorf("pause a person's queued messages: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// StartingHumanItems lists human sends whose transcript append may have happened
// before the process stopped. Network continuations have a separate admission path.
func (s *Store) StartingHumanItems(ctx context.Context) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, chat_id, user_id FROM chat_queued_messages WHERE state='starting' AND NOT `+isNetworkContinuation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Item
	for rows.Next() {
		var item Item
		if err := rows.Scan(&item.ID, &item.ChatID, &item.UserID); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// PauseAllAfterRestart pauses ordinary chat turns and resets claimed waits.
// An explicit network wait keeps its pending wake, including an interrupted
// claim. So does a chat whose whole queue waited for its agent to finish
// elsewhere (the mailbox): nothing it waited for was interrupted, and the
// mailbox wake starts it. A starting item still marked never got its agent
// and was never saved (ClearAgentWait runs before the save), so it goes
// back to queued too; one whose mark was cleared may have been saved and
// pauses, which the user resolves. A chat whose queue waited for its own run pauses
// whole, so nothing overtakes the paused item. User-paused items stay
// paused.
func (s *Store) PauseAllAfterRestart(ctx context.Context) error {
	return s.resetAfterRestart(ctx, true, nil)
}

// ResetAfterTranscriptCheck leaves an unreadable human claim in starting.
// That state excludes automatic claims and manual promotion in the same chat.
func (s *Store) ResetAfterTranscriptCheck(ctx context.Context, checked []string) error {
	return s.resetAfterRestart(ctx, false, checked)
}

func (s *Store) resetAfterRestart(ctx context.Context, all bool, checked []string) error {
	ids, err := json.Marshal(checked)
	if err != nil {
		return err
	}
	const eligible = `(state <> 'starting' OR ? OR ` + isNetworkContinuation + ` OR id IN (SELECT value FROM json_each(?)))`
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := formatTime(s.now())
	// First, while every row still has its state from before the restart:
	// a chat with any item that waited for the chat's own run pauses whole.
	if _, err := tx.ExecContext(ctx, `UPDATE chat_queued_messages SET state='paused', updated_at=?
		WHERE state IN ('queued', 'starting') AND `+eligible+` AND agent_id <> '' AND chat_id IN (
			SELECT chat_id FROM chat_queued_messages WHERE state IN ('queued', 'starting') AND agent_id = '' AND NOT `+isNetworkContinuation+`
		)`, now, all, string(ids)); err != nil {
		return fmt.Errorf("pause queues after restart: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_queued_messages
		SET state=CASE WHEN `+isNetworkContinuation+` AND `+networkRequestsActive+` THEN 'queued'
			WHEN agent_id <> '' THEN 'queued' ELSE 'paused' END, updated_at=?
		WHERE state IN ('queued', 'starting') AND `+eligible, now, all, string(ids)); err != nil {
		return fmt.Errorf("pause queues after restart: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_credential_waits SET state = 'waiting', updated_at = ? WHERE state = 'starting'`, now); err != nil {
		return fmt.Errorf("reset credential waits after restart: %w", err)
	}
	return tx.Commit()
}

// MarkAgentWait records that a chat's queue waits for agentID to finish
// work elsewhere (the serial mailbox). It marks every queued or starting
// item of the chat, so the mark survives a restart and the agent's release
// finds the chat.
func (s *Store) MarkAgentWait(ctx context.Context, chatID, agentID string) error {
	if chatID == "" || agentID == "" {
		return ErrInvalid
	}
	return markAgentWait(ctx, s.db, chatID, agentID, formatTime(s.now()))
}

func markAgentWait(ctx context.Context, ex execer, chatID, agentID, now string) error {
	if _, err := ex.ExecContext(ctx, `UPDATE chat_queued_messages SET agent_id = ?, updated_at = ? WHERE chat_id = ? AND state IN ('queued', 'starting') AND agent_id <> ?`, agentID, now, chatID, agentID); err != nil {
		return fmt.Errorf("mark chat waiting for agent: %w", err)
	}
	return nil
}

// ClearAgentWait drops the mailbox mark from every queued or starting item
// of a chat: the chat won its agent, so what is left of its queue waits for
// the chat's own run (B4) again, and a restart pauses it like any queue
// behind an interrupted run. The chat bridge clears the mark before it saves
// the started item, so a starting row that still carries a mark was never
// saved and a restart may safely put it back to queued.
func (s *Store) ClearAgentWait(ctx context.Context, chatID string) error {
	if chatID == "" {
		return ErrInvalid
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET agent_id = '', updated_at = ? WHERE chat_id = ? AND agent_id <> '' AND state IN ('queued', 'starting')`, formatTime(s.now()), chatID); err != nil {
		return fmt.Errorf("clear chat agent wait: %w", err)
	}
	return nil
}

// MarkQueuedForAgent hands the queued items of an idle chat to agentID's
// mailbox once the chat's own run ended successfully, so its next item
// starts in acceptance order with the agent's other waiting chats instead
// of racing them for the agent. It marks queued rows only: a starting row
// may already be saved, and a mark on it would let a restart run it again
// (ClearAgentWait). marked reports whether any row was queued. The chat is
// idle, so nothing a restart could interrupt is left behind the marks.
func (s *Store) MarkQueuedForAgent(ctx context.Context, chatID, agentID string) (marked bool, err error) {
	if chatID == "" || agentID == "" {
		return false, ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET agent_id = ?, updated_at = ? WHERE chat_id = ? AND state = 'queued'`, agentID, formatTime(s.now()), chatID)
	if err != nil {
		return false, fmt.Errorf("mark queued messages for agent: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ChatAgentWait returns the agent a chat's queue waits for in the mailbox,
// "" when no queued or starting item of the chat is marked.
func (s *Store) ChatAgentWait(ctx context.Context, chatID string) (string, error) {
	var agentID string
	err := s.db.QueryRowContext(ctx, `SELECT agent_id FROM chat_queued_messages WHERE chat_id = ? AND agent_id <> '' AND state IN ('queued', 'starting') LIMIT 1`, chatID).Scan(&agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read chat agent wait: %w", err)
	}
	return agentID, nil
}

// OlderChatWaits reports whether another chat of agentID waits in the
// mailbox, able to start, with a message queued before every pending
// (queued or starting) message of chatID: that chat is owed the agent
// first. A chat with nothing pending has no place in line and gets false.
func (s *Store) OlderChatWaits(ctx context.Context, agentID, chatID string) (bool, error) {
	if agentID == "" || chatID == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_queued_messages
		WHERE agent_id = ? AND chat_id <> ? AND state = 'queued' AND `+networkRequestsActive+` AND `+chatMayStart+`
		AND (created_at, rowid) < (SELECT p.created_at, p.rowid FROM chat_queued_messages p WHERE p.chat_id = ? AND p.state IN ('queued', 'starting') ORDER BY p.created_at, p.rowid LIMIT 1)`,
		agentID, chatID, chatID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("check older mailbox chats: %w", err)
	}
	return n > 0, nil
}

// ChatWaitsForAgent reports whether chatID has a queued message that waits in
// agentID's mailbox and could start. Paused messages, and a chat held by a
// starting item or a credential wait, do not count: nothing would run them
// soon, so a new message must not line up behind them.
func (s *Store) ChatWaitsForAgent(ctx context.Context, agentID, chatID string) (bool, error) {
	if agentID == "" || chatID == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_queued_messages
		WHERE agent_id = ? AND chat_id = ? AND state = 'queued' AND `+networkRequestsActive+` AND `+chatMayStart, agentID, chatID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("check the chat's mailbox wait: %w", err)
	}
	return n > 0, nil
}

// MailboxChats lists the chats whose queue waits for agentID and could start
// now, ordered by the time their oldest queued item was queued, oldest
// first, at most limit. A chat with a starting item or a credential wait is
// left out.
func (s *Store) MailboxChats(ctx context.Context, agentID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx, `SELECT chat_id FROM (
			SELECT chat_id, created_at, rowid AS insertion_order,
				ROW_NUMBER() OVER (PARTITION BY chat_id ORDER BY created_at, rowid) AS rank
			FROM chat_queued_messages WHERE agent_id = ? AND state = 'queued'
				AND `+networkRequestsActive+` AND `+chatMayStart+`
		) WHERE rank = 1 ORDER BY created_at, insertion_order LIMIT ?`, agentID, limit)
	if err != nil {
		return nil, fmt.Errorf("list mailbox chats: %w", err)
	}
	defer rows.Close()
	chats := []string{}
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			return nil, fmt.Errorf("list mailbox chats: %w", err)
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}

// WaitsForAgent reports whether chatID still has a queued or starting item
// that waits for agentID.
func (s *Store) WaitsForAgent(ctx context.Context, chatID, agentID string) (bool, error) {
	if chatID == "" || agentID == "" {
		return false, nil
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ? AND agent_id = ? AND state IN ('queued', 'starting')`, chatID, agentID).Scan(&n); err != nil {
		return false, fmt.Errorf("check chat waits for agent: %w", err)
	}
	return n > 0, nil
}

// MailboxAgents lists the agents some queued item waits for.
func (s *Store) MailboxAgents(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT agent_id FROM chat_queued_messages WHERE agent_id <> '' AND state = 'queued' ORDER BY agent_id`)
	if err != nil {
		return nil, fmt.Errorf("list mailbox agents: %w", err)
	}
	defer rows.Close()
	agents := []string{}
	for rows.Next() {
		var agent string
		if err := rows.Scan(&agent); err != nil {
			return nil, fmt.Errorf("list mailbox agents: %w", err)
		}
		agents = append(agents, agent)
	}
	return agents, rows.Err()
}

// UnmarkedQueuedChats lists chats that could start a queued item which waits
// for no agent (MailboxAgents does not see it) and where no such item changed
// for at least after, oldest first, at most limit. Network continuations have a
// sweep of their own.
func (s *Store) UnmarkedQueuedChats(ctx context.Context, after time.Duration, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chat_id FROM chat_queued_messages
		WHERE agent_id = '' AND state = 'queued' AND NOT `+isNetworkContinuation+` AND `+chatMayStart+`
		GROUP BY chat_id HAVING MAX(updated_at) <= ? ORDER BY MIN(updated_at), chat_id LIMIT ?`, formatTime(s.now().Add(-after)), limit)
	if err != nil {
		return nil, fmt.Errorf("list unmarked queued chats: %w", err)
	}
	defer rows.Close()
	chats := []string{}
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			return nil, fmt.Errorf("list unmarked queued chats: %w", err)
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}

// HeldByCredentialWait reports whether a chat has a saved message waiting
// for a model credential, which its queued items wait behind.
func (s *Store) HeldByCredentialWait(ctx context.Context, chatID string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_credential_waits WHERE chat_id = ?`, chatID).Scan(&n); err != nil {
		return false, fmt.Errorf("count credential waits: %w", err)
	}
	return n > 0, nil
}

// HasQueued reports whether a chat has at least one queued (not paused)
// item.
func (s *Store) HasQueued(ctx context.Context, chatID string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ? AND state = 'queued'`, chatID).Scan(&n); err != nil {
		return false, fmt.Errorf("count queued messages: %w", err)
	}
	return n > 0, nil
}

// WaitsForPlace reports whether messageID of a chat waits for a run place; an
// empty messageID asks for any message of the chat.
func (s *Store) WaitsForPlace(ctx context.Context, chatID, messageID string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_credential_waits WHERE chat_id = ? AND reason = 'place' AND (? = '' OR message_id = ?)`, chatID, messageID, messageID).Scan(&n); err != nil {
		return false, fmt.Errorf("check place waits: %w", err)
	}
	return n > 0, nil
}

// PlaceWaits lists the messages waiting for a run place that can be next: the
// oldest of each chat, oldest first. A chat whose oldest one is starting has
// none. There is no limit: what a full crew holds must not hide the others.
func (s *Store) PlaceWaits(ctx context.Context) ([]Wait, error) {
	return s.queryWaits(ctx, `SELECT `+waitColumns+` FROM chat_credential_waits AS w WHERE state = 'waiting' AND reason = 'place'
		AND NOT EXISTS (SELECT 1 FROM chat_credential_waits AS older WHERE older.chat_id = w.chat_id AND older.reason = 'place'
			AND (older.created_at, older.rowid) < (w.created_at, w.rowid))
		ORDER BY created_at, rowid`)
}

// AddWait records (or refreshes) a wait for a saved message.
func (s *Store) AddWait(ctx context.Context, w Wait) error {
	if w.ChatID == "" || w.MessageID == "" || w.UserID == "" || w.AgentID == "" {
		return ErrInvalid
	}
	now := formatTime(s.now())
	_, err := s.db.ExecContext(ctx, `INSERT INTO chat_credential_waits
		(chat_id, message_id, user_id, agent_id, provider, state, created_at, updated_at, authority, reason)
		VALUES (?, ?, ?, ?, ?, 'waiting', ?, ?, ?, ?)
		ON CONFLICT(chat_id, message_id) DO UPDATE SET state = 'waiting', reason = excluded.reason, provider = excluded.provider, updated_at = excluded.updated_at,
		    authority = CASE WHEN excluded.authority <> '' THEN excluded.authority ELSE chat_credential_waits.authority END`,
		w.ChatID, w.MessageID, w.UserID, w.AgentID, w.Provider, now, now, w.Authority, w.Reason)
	if err != nil {
		return fmt.Errorf("add credential wait: %w", err)
	}
	return nil
}

const waitColumns = `chat_id, message_id, user_id, agent_id, provider, state, created_at, authority, reason`

func scanWait(row interface{ Scan(...any) error }) (Wait, error) {
	var w Wait
	var created string
	if err := row.Scan(&w.ChatID, &w.MessageID, &w.UserID, &w.AgentID, &w.Provider, &w.State, &created, &w.Authority, &w.Reason); err != nil {
		return Wait{}, err
	}
	w.CreatedAt = parseTime(created)
	return w, nil
}

func (s *Store) queryWaits(ctx context.Context, query string, args ...any) ([]Wait, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list credential waits: %w", err)
	}
	defer rows.Close()
	waits := []Wait{}
	for rows.Next() {
		w, err := scanWait(rows)
		if err != nil {
			return nil, fmt.Errorf("list credential waits: %w", err)
		}
		waits = append(waits, w)
	}
	return waits, rows.Err()
}

// WaitingWaits lists the messages waiting for a model credential, least recently checked first (never
// checked before any), then oldest, at most limit. Waits whose agent never
// gets a credential are marked checked by each sweep and so move behind the
// rest instead of filling every batch.
func (s *Store) WaitingWaits(ctx context.Context, limit int) ([]Wait, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryWaits(ctx, `SELECT `+waitColumns+` FROM chat_credential_waits WHERE state = 'waiting' AND reason = '' ORDER BY checked_at, created_at, chat_id, message_id LIMIT ?`, limit)
}

// MarkWaitChecked records that a sweep looked at a wait and left it waiting.
func (s *Store) MarkWaitChecked(ctx context.Context, chatID, messageID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_credential_waits SET checked_at = ? WHERE chat_id = ? AND message_id = ? AND state = 'waiting'`, formatTime(s.now()), chatID, messageID)
	if err != nil {
		return fmt.Errorf("mark credential wait checked: %w", err)
	}
	return nil
}

// ExpiredWaits lists credential waits created before cutoff, oldest first. A
// wait for a run place has no time limit.
func (s *Store) ExpiredWaits(ctx context.Context, cutoff time.Time, limit int) ([]Wait, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryWaits(ctx, `SELECT `+waitColumns+` FROM chat_credential_waits WHERE state = 'waiting' AND reason = '' AND created_at < ? ORDER BY created_at, chat_id, message_id LIMIT ?`, formatTime(cutoff), limit)
}

// ChatWaits lists the waits of one chat, for a credential or a run place.
func (s *Store) ChatWaits(ctx context.Context, chatID string) ([]Wait, error) {
	return s.queryWaits(ctx, `SELECT `+waitColumns+` FROM chat_credential_waits WHERE chat_id = ? ORDER BY created_at, message_id`, chatID)
}

// MessageRuns returns the runs messageID started in chatID.
func (s *Store) MessageRuns(ctx context.Context, chatID, messageID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT start.trace_id FROM journal_entries AS start
JOIN chats AS chat ON chat.id = ? AND chat.workspace_id = start.workspace_id
WHERE start.entry_type = 'run.started' AND json_valid(start.payload)
  AND json_extract(start.payload, '$.chat_id') = ?
  AND json_extract(start.payload, '$.trigger_message_id') = ?
  AND start.trace_id <> ''`, chatID, chatID, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []string
	for rows.Next() {
		var run string
		if err := rows.Scan(&run); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// ClaimWait moves one wait from waiting to starting. Exactly one caller
// gets true for a given row; that caller runs the message.
func (s *Store) ClaimWait(ctx context.Context, chatID, messageID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE chat_credential_waits SET state = 'starting', updated_at = ? WHERE chat_id = ? AND message_id = ? AND state = 'waiting'`, formatTime(s.now()), chatID, messageID)
	if err != nil {
		return false, fmt.Errorf("claim credential wait: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ReleaseWait puts a claimed wait back to waiting (the run could not start).
func (s *Store) ReleaseWait(ctx context.Context, chatID, messageID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_credential_waits SET state = 'waiting', updated_at = ? WHERE chat_id = ? AND message_id = ? AND state = 'starting'`, formatTime(s.now()), chatID, messageID)
	if err != nil {
		return fmt.Errorf("release credential wait: %w", err)
	}
	return nil
}

// WithdrawWait removes a wait on behalf of the message's author. One that is
// starting is no longer waiting: its run has to be stopped.
func (s *Store) WithdrawWait(ctx context.Context, chatID, messageID, userID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM chat_credential_waits WHERE chat_id = ? AND message_id = ? AND user_id = ? AND state = 'waiting'`, chatID, messageID, userID)
	if err != nil {
		return fmt.Errorf("withdraw waiting message: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	var author string
	err = s.db.QueryRowContext(ctx, `SELECT user_id FROM chat_credential_waits WHERE chat_id = ? AND message_id = ?`, chatID, messageID).Scan(&author)
	switch {
	case err == nil && author != userID:
		return ErrNotAuthor
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("withdraw waiting message: %w", err)
	}
	return ErrNotFound
}

// WithdrawWaits removes every waiting message of one person in a chat and
// returns their ids.
func (s *Store) WithdrawWaits(ctx context.Context, chatID, userID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `DELETE FROM chat_credential_waits WHERE chat_id = ? AND user_id = ? AND state = 'waiting' RETURNING message_id`, chatID, userID)
	if err != nil {
		return nil, fmt.Errorf("withdraw waiting messages: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return ids, fmt.Errorf("withdraw waiting messages: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteWait removes a wait (the message ran, or can no longer run).
func (s *Store) DeleteWait(ctx context.Context, chatID, messageID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chat_credential_waits WHERE chat_id = ? AND message_id = ?`, chatID, messageID)
	if err != nil {
		return fmt.Errorf("delete credential wait: %w", err)
	}
	return nil
}
