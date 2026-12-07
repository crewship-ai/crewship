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
}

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
	// Authority: the sender's receipt (JSON), never sent to clients.
	Authority string `json:"-"`
}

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
	if chatID == "" || userID == "" || strings.TrimSpace(content) == "" || len(content) > MaxContentBytes || maxTurns < 0 {
		return Item{}, ErrInvalid
	}
	if attachments == nil {
		attachments = []Attachment{}
	}
	rawAttachments, err := json.Marshal(attachments)
	if err != nil {
		return Item{}, fmt.Errorf("encode attachments: %w", err)
	}
	id, err := insertQueued(ctx, s.db, s.now(), chatID, userID, content, string(rawAttachments), maxTurns, authority)
	if err != nil {
		return Item{}, err
	}
	return s.Get(ctx, chatID, id)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertQueued appends one queued item. One statement: the count, the
// position and the insert cannot race a concurrent enqueue into a duplicate
// position or past the cap.
func insertQueued(ctx context.Context, ex execer, now time.Time, chatID, userID, content, rawAttachments string, maxTurns int, authority string) (string, error) {
	id, err := newID()
	if err != nil {
		return "", err
	}
	res, err := ex.ExecContext(ctx, `INSERT INTO chat_queued_messages
		(id, chat_id, user_id, content, attachments, max_turns, position, state, created_at, updated_at, authority)
		SELECT ?, ?, ?, ?, ?, ?, COALESCE((SELECT MAX(position) FROM chat_queued_messages WHERE chat_id = ?), 0) + 1, 'queued', ?, ?, ?
		WHERE (SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ?) < ?`,
		id, chatID, userID, content, rawAttachments, maxTurns, chatID, formatTime(now), formatTime(now), authority, chatID, MaxQueuedPerChat)
	if err != nil {
		return "", fmt.Errorf("enqueue chat message: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrQueueFull
	}
	return id, nil
}

const itemColumns = `id, chat_id, user_id, content, attachments, max_turns, position, state, created_at, not_run_reason, authority,` + isNetworkContinuation

func scanItem(row interface{ Scan(...any) error }) (Item, error) {
	var it Item
	var rawAttachments, created string
	if err := row.Scan(&it.ID, &it.ChatID, &it.UserID, &it.Content, &rawAttachments, &it.MaxTurns, &it.Position, &it.State, &created, &it.NotRunReason, &it.Authority, &it.NetworkContinuation); err != nil {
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
	it, err := scanItem(s.db.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM chat_queued_messages WHERE chat_id = ? AND id = ?`, chatID, id))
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

// ClaimNext moves the first queued item of a chat to starting and returns
// it. ok is false when nothing is queued (paused items are never claimed).
// The conditional update is the claim: a concurrent caller that picked the
// same row affects zero rows and tries the next one.
func (s *Store) ClaimNext(ctx context.Context, chatID string) (Item, bool, error) {
	for range 4 {
		var id string
		err := s.db.QueryRowContext(ctx, `SELECT id FROM chat_queued_messages WHERE chat_id = ? AND state = 'queued' AND `+networkRequestsActive+` ORDER BY position, created_at, id LIMIT 1`, chatID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return Item{}, false, nil
		}
		if err != nil {
			return Item{}, false, fmt.Errorf("claim queued message: %w", err)
		}
		res, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET state = 'starting', updated_at = ? WHERE id = ? AND chat_id = ? AND state = 'queued' AND `+networkRequestsActive, formatTime(s.now()), id, chatID)
		if err != nil {
			return Item{}, false, fmt.Errorf("claim queued message: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			it, err := s.Get(ctx, chatID, id)
			return it, err == nil, err
		}
	}
	return Item{}, false, nil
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
	res, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET state = 'paused', updated_at = ? WHERE chat_id = ? AND state = 'queued'`, formatTime(s.now()), chatID)
	if err != nil {
		return 0, fmt.Errorf("pause chat queue: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// PauseAllAfterRestart pauses ordinary chat turns and resets claimed waits.
// An explicit network wait keeps its pending wake, including an interrupted
// claim. User-paused items stay paused.
func (s *Store) PauseAllAfterRestart(ctx context.Context) error {
	now := formatTime(s.now())
	if _, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages
		SET state=CASE WHEN `+isNetworkContinuation+` AND `+networkRequestsActive+` THEN 'queued' ELSE 'paused' END, updated_at=?
		WHERE state IN ('queued', 'starting')`, now); err != nil {
		return fmt.Errorf("pause queues after restart: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE chat_credential_waits SET state = 'waiting', updated_at = ? WHERE state = 'starting'`, now); err != nil {
		return fmt.Errorf("reset credential waits after restart: %w", err)
	}
	return nil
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

// AddWait records (or refreshes) a credential wait for a saved message.
func (s *Store) AddWait(ctx context.Context, w Wait) error {
	if w.ChatID == "" || w.MessageID == "" || w.UserID == "" || w.AgentID == "" {
		return ErrInvalid
	}
	now := formatTime(s.now())
	_, err := s.db.ExecContext(ctx, `INSERT INTO chat_credential_waits
		(chat_id, message_id, user_id, agent_id, provider, state, created_at, updated_at, authority)
		VALUES (?, ?, ?, ?, ?, 'waiting', ?, ?, ?)
		ON CONFLICT(chat_id, message_id) DO UPDATE SET state = 'waiting', provider = excluded.provider, updated_at = excluded.updated_at,
		    authority = CASE WHEN excluded.authority <> '' THEN excluded.authority ELSE chat_credential_waits.authority END`,
		w.ChatID, w.MessageID, w.UserID, w.AgentID, w.Provider, now, now, w.Authority)
	if err != nil {
		return fmt.Errorf("add credential wait: %w", err)
	}
	return nil
}

const waitColumns = `chat_id, message_id, user_id, agent_id, provider, state, created_at, authority`

func scanWait(row interface{ Scan(...any) error }) (Wait, error) {
	var w Wait
	var created string
	if err := row.Scan(&w.ChatID, &w.MessageID, &w.UserID, &w.AgentID, &w.Provider, &w.State, &created, &w.Authority); err != nil {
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

// WaitingWaits lists waiting rows, least recently checked first (never
// checked before any), then oldest, at most limit. Waits whose agent never
// gets a credential are marked checked by each sweep and so move behind the
// rest instead of filling every batch.
func (s *Store) WaitingWaits(ctx context.Context, limit int) ([]Wait, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryWaits(ctx, `SELECT `+waitColumns+` FROM chat_credential_waits WHERE state = 'waiting' ORDER BY checked_at, created_at, chat_id, message_id LIMIT ?`, limit)
}

// MarkWaitChecked records that a sweep looked at a wait and left it waiting.
func (s *Store) MarkWaitChecked(ctx context.Context, chatID, messageID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_credential_waits SET checked_at = ? WHERE chat_id = ? AND message_id = ? AND state = 'waiting'`, formatTime(s.now()), chatID, messageID)
	if err != nil {
		return fmt.Errorf("mark credential wait checked: %w", err)
	}
	return nil
}

// ExpiredWaits lists waiting rows created before cutoff, oldest first.
func (s *Store) ExpiredWaits(ctx context.Context, cutoff time.Time, limit int) ([]Wait, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryWaits(ctx, `SELECT `+waitColumns+` FROM chat_credential_waits WHERE state = 'waiting' AND created_at < ? ORDER BY created_at, chat_id, message_id LIMIT ?`, formatTime(cutoff), limit)
}

// ChatWaits lists the credential waits of one chat.
func (s *Store) ChatWaits(ctx context.Context, chatID string) ([]Wait, error) {
	return s.queryWaits(ctx, `SELECT `+waitColumns+` FROM chat_credential_waits WHERE chat_id = ? ORDER BY created_at, message_id`, chatID)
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

// DeleteWait removes a wait (the message ran, or can no longer run).
func (s *Store) DeleteWait(ctx context.Context, chatID, messageID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM chat_credential_waits WHERE chat_id = ? AND message_id = ?`, chatID, messageID)
	if err != nil {
		return fmt.Errorf("delete credential wait: %w", err)
	}
	return nil
}
