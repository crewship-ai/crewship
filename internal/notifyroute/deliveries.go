package notifyroute

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Delivery is one row of the notification_deliveries outbox/log (v154).
//
// The json tags are load-bearing, not decoration: this struct is serialized
// straight out of GET /api/v1/notification-deliveries, and both clients — the
// CLI's `notifychannel deliveries` table and the dashboard's Deliveries view —
// read snake_case keys. Without tags the API emitted Go field names, and
// Go's case-insensitive unmarshal fallback hid half of it: `ID` still matched
// `id`, but `ChannelID` never matched `channel_id`, so those columns arrived
// empty. api.TestDeliveriesWireIsSnakeCase pins the names on the wire.
type Delivery struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	ChannelID   string `json:"channel_id"`
	UserID      string `json:"user_id"`
	Category    string `json:"category"`
	DedupKey    string `json:"dedup_key"`
	SourceKind  string `json:"source_kind"`
	SourceID    string `json:"source_id"`
	Title       string `json:"title"`
	Status      string `json:"status"` // pending | sent | failed | dropped_pref | dropped_rate
	Error       string `json:"error,omitempty"`
	Attempts    int    `json:"attempts"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	SentAt      string `json:"sent_at,omitempty"`
}

// Delivery statuses.
const (
	StatusPending     = "pending"
	StatusSent        = "sent"
	StatusFailed      = "failed"
	StatusDroppedPref = "dropped_pref"
	StatusDroppedRate = "dropped_rate"
)

// DeliveryStore is the persistence layer for notification_deliveries.
type DeliveryStore struct {
	db *sql.DB
}

func NewDeliveryStore(db *sql.DB) *DeliveryStore { return &DeliveryStore{db: db} }

// InsertPending writes a new outbox row with status='pending'. The
// (channel_id, dedup_key) UNIQUE index makes this INSERT OR IGNORE — a
// re-fired source event (retried hook, duplicate inbox write) coalesces
// into the existing row instead of creating a sibling. Returns
// (id, created bool, err); created=false means the row already existed
// (coalesced) and the caller should NOT attempt delivery again.
func (s *DeliveryStore) InsertPending(ctx context.Context, d Delivery) (id string, created bool, err error) {
	id = generateID("del")
	res, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO notification_deliveries
		    (id, workspace_id, channel_id, user_id, category, dedup_key, source_kind, source_id, title, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending')`,
		id, d.WorkspaceID, d.ChannelID, nullStr(d.UserID), d.Category, d.DedupKey,
		nullStr(d.SourceKind), nullStr(d.SourceID), nullStr(d.Title))
	if err != nil {
		return "", false, fmt.Errorf("notifyroute: insert delivery: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// Coalesced: look up the existing row's id so callers that log it
		// still have something to point at.
		var existing string
		_ = s.db.QueryRowContext(ctx,
			`SELECT id FROM notification_deliveries WHERE channel_id = ? AND dedup_key = ?`,
			d.ChannelID, d.DedupKey).Scan(&existing)
		return existing, false, nil
	}
	return id, true, nil
}

// InsertDropped writes a terminal dropped_pref/dropped_rate row directly
// (no pending state — the router decided NOT to attempt delivery). Same
// coalescing semantics as InsertPending.
func (s *DeliveryStore) InsertDropped(ctx context.Context, d Delivery, status string) error {
	id := generateID("del")
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO notification_deliveries
		    (id, workspace_id, channel_id, user_id, category, dedup_key, source_kind, source_id, title, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, d.WorkspaceID, d.ChannelID, nullStr(d.UserID), d.Category, d.DedupKey,
		nullStr(d.SourceKind), nullStr(d.SourceID), nullStr(d.Title), status)
	if err != nil {
		return fmt.Errorf("notifyroute: insert dropped delivery: %w", err)
	}
	return nil
}

// MarkSent flips a pending row to sent.
func (s *DeliveryStore) MarkSent(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE notification_deliveries
		SET status = 'sent', attempts = attempts + 1,
		    error = CASE WHEN substr(error,1,?) = ? THEN NULL ELSE error END,
		    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
		    sent_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`, len(waitingPrefix), waitingPrefix, id)
	if err != nil {
		return fmt.Errorf("notifyroute: mark delivery sent: %w", err)
	}
	return nil
}

// MarkFailed flips a pending row to failed, recording the error.
func (s *DeliveryStore) MarkFailed(ctx context.Context, id, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE notification_deliveries
		SET status = 'failed', attempts = attempts + 1, error = ?,
		    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`, errMsg, id)
	if err != nil {
		return fmt.Errorf("notifyroute: mark delivery failed: %w", err)
	}
	return nil
}

// markSourceUnavailable permanently closes a retry whose recipient lost
// access to the source or whose channel is off. A concurrent successful delivery stays recorded.
func (s *DeliveryStore) markSourceUnavailable(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE notification_deliveries SET status = 'dropped_pref',
		    error = 'recipient, source or channel no longer available',
		    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ? AND status IN ('pending','failed')`, id)
	return err
}

// waitingPrefix starts the error of a delivery that waits because nobody could
// tell whether it may be sent. The error ends with the number of checks and the
// time of the next one, which is what an admin sees and the sweep goes by.
const waitingPrefix = "Not sent yet: who may read this could not be checked"

const waitingTime = "2006-01-02T15:04:05.000Z"

// postpone puts the next check off, twice as far each time. It is not an attempt
// to deliver.
func (s *DeliveryStore) postpone(ctx context.Context, d Delivery, now time.Time) error {
	checks := 0
	if rest, ok := strings.CutPrefix(d.Error, waitingPrefix); ok {
		_, _ = fmt.Sscanf(rest, " (check %d,", &checks)
	}
	wait := recoveryMaxWait
	if checks < 8 {
		wait = min(wait, recoveryInterval<<checks)
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE notification_deliveries SET error = ?,
		    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ? AND status IN ('pending','failed')`,
		fmt.Sprintf("%s (check %d, next %s)", waitingPrefix, checks+1, now.Add(wait).UTC().Format(waitingTime)), d.ID)
	return err
}

// ListRecoverable returns outbox rows that are stuck and worth another
// delivery attempt: still pending (the process died between InsertPending
// and MarkSent/MarkFailed) or failed (a transient dispatch error), under
// the per-row attempt cap, and not touched within graceSecs (so an
// in-flight first attempt is never double-fired, and failed rows back off).
// A postponed row waits for its own time.
// Global across workspaces — this backs the boot/periodic recovery sweep
// that makes the delivery outbox actually survive a restart (v161). Newest
// first, capped, so one sweep can't scan an unbounded backlog.
func (s *DeliveryStore) ListRecoverable(ctx context.Context, maxAttempts, graceSecs, limit int) ([]Delivery, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, workspace_id, channel_id, COALESCE(user_id,''), category, dedup_key,
       COALESCE(source_kind,''), COALESCE(source_id,''), COALESCE(title,''),
       status, COALESCE(error,''), attempts, created_at, updated_at, COALESCE(sent_at,'')
FROM notification_deliveries
WHERE status IN ('pending','failed')
  AND attempts < ?
  AND updated_at < strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)
  AND (substr(COALESCE(error,''),1,?) <> ? OR substr(error,-25,24) <= strftime('%Y-%m-%dT%H:%M:%fZ','now'))
ORDER BY created_at DESC
LIMIT ?`,
		maxAttempts, fmt.Sprintf("-%d seconds", graceSecs), len(waitingPrefix), waitingPrefix, limit)
	if err != nil {
		return nil, fmt.Errorf("notifyroute: list recoverable deliveries: %w", err)
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		var d Delivery
		if err := rows.Scan(&d.ID, &d.WorkspaceID, &d.ChannelID, &d.UserID, &d.Category, &d.DedupKey,
			&d.SourceKind, &d.SourceID, &d.Title, &d.Status, &d.Error, &d.Attempts,
			&d.CreatedAt, &d.UpdatedAt, &d.SentAt); err != nil {
			return nil, fmt.Errorf("notifyroute: scan recoverable: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListFilter narrows List's result set. Zero-value fields are unfiltered.
type ListFilter struct {
	Status    string
	ChannelID string
	Category  string
	Limit     int
}

// List returns a workspace's delivery-log rows, newest first — backs
// GET /api/v1/notification-deliveries. Read-only, no secrets involved
// Private work notices stay in the recipient's inbox and internal retry queue.
func (s *DeliveryStore) List(ctx context.Context, workspaceID string, f ListFilter) ([]Delivery, error) {
	q := `
SELECT id, workspace_id, channel_id, COALESCE(user_id,''), category, dedup_key,
       COALESCE(source_kind,''), COALESCE(source_id,''), COALESCE(title,''),
       status, COALESCE(error,''), attempts, created_at, updated_at, COALESCE(sent_at,'')
FROM notification_deliveries
WHERE workspace_id = ? AND COALESCE(source_kind,'') <> ?`
	args := []any{workspaceID, privateWorkFailureSource}
	if f.Status != "" {
		q += ` AND status = ?`
		args = append(args, f.Status)
	}
	if f.ChannelID != "" {
		q += ` AND channel_id = ?`
		args = append(args, f.ChannelID)
	}
	if f.Category != "" {
		q += ` AND category = ?`
		args = append(args, f.Category)
	}
	q += ` ORDER BY created_at DESC`
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q += ` LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("notifyroute: list deliveries: %w", err)
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		var d Delivery
		if err := rows.Scan(&d.ID, &d.WorkspaceID, &d.ChannelID, &d.UserID, &d.Category, &d.DedupKey,
			&d.SourceKind, &d.SourceID, &d.Title, &d.Status, &d.Error, &d.Attempts,
			&d.CreatedAt, &d.UpdatedAt, &d.SentAt); err != nil {
			return nil, fmt.Errorf("notifyroute: scan delivery: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
