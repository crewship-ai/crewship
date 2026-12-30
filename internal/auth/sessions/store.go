// Package sessions backs the auth lifecycle with a row per active
// refresh-token chain in user_sessions (migrations v63 + v64). Every API and
// WebSocket request flows through Get(sid) — if the row is missing or
// has revoked_at != NULL, auth fails with session_revoked. signOut,
// password-change, admin force-logout, and refresh rotation all flip
// revoked_at; that's the single chokepoint for invalidating any access
// or WS ticket already minted under the same session.
//
// last_used_at is updated lazily: an in-memory cache throttles writes
// to at-most-once-per-60-seconds per session so hot-path requests don't
// take a SQLite write each. The persisted timestamp is therefore
// approximate (within ~60s) — fine for the "Active sessions" UI but
// not appropriate for security-critical accounting. The server's
// request store also defers the write itself (WithDeferredTouches), so
// it lags by up to LastUsedFlushDelay more.
package sessions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Reasons emitted into user_sessions.revoked_reason. Pinned strings so
// the Active-sessions UI and audit queries don't have to guess.
const (
	ReasonLogout         = "logout"
	ReasonAdminForce     = "admin_force"
	ReasonRotation       = "rotation"
	ReasonPasswordChange = "password_change"
	// ReasonNewSignIn: somebody signed in again in the same browser.
	ReasonNewSignIn = "new_sign_in"
)

// LastUsedThrottle is the minimum interval between two persisted
// last_used_at updates for the same session. Smaller = more accurate
// "Last seen" UI; larger = fewer SQLite writes on hot endpoints. 60s
// is the documented contract.
const LastUsedThrottle = 60 * time.Second

// ErrNotFound is returned when a session id does not exist (or has
// been GC'd). Distinct from "exists but revoked" — that returns the
// row with RevokedAt set.
var ErrNotFound = errors.New("session not found")

// Session mirrors a single user_sessions row.
type Session struct {
	ID                string
	UserID            string
	CreatedAt         time.Time
	ExpiresAt         time.Time
	LastUsedAt        time.Time
	RevokedAt         *time.Time
	RevokedReason     string
	UserAgent         string
	IP                string
	CurrentRefreshJti string // empty until first refresh rotation
}

// Active is true iff the session has not been revoked AND has not
// passed its absolute expires_at. The middleware should treat both
// conditions as "session_revoked" for the response code (the user
// can't tell them apart and shouldn't need to).
func (s *Session) Active(now time.Time) bool {
	if s.RevokedAt != nil {
		return false
	}
	return now.Before(s.ExpiresAt)
}

// Store is the persistence interface. Implemented by *DBStore against
// the migrations v63/v64 schema; tests can plug in MemStore for isolation.
type Store interface {
	Create(ctx context.Context, userID, userAgent, ip string, ttl time.Duration) (*Session, error)
	Get(ctx context.Context, id string) (*Session, error)
	ListActiveForUser(ctx context.Context, userID string) ([]*Session, error)
	Revoke(ctx context.Context, id, reason string) error
	RevokeAllForUser(ctx context.Context, userID, reason string) (int64, error)
	TouchLastUsed(ctx context.Context, id string) error

	// RotateRefreshJti is the CAS step at the heart of the refresh-
	// token-reuse detection (OWASP ASVS 3.7.4). The caller passes the
	// JTI it received in the inbound refresh token; we update only if
	// it matches the row's current_refresh_jti (or the row has none
	// yet, allowing the very first rotation). Missing, revoked and
	// expired sessions return ErrNotFound. An active session with
	// a mismatched JTI returns ErrJTIMismatch and the caller MUST
	// revoke the entire session.
	RotateRefreshJti(ctx context.Context, sessionID, expectedJti, newJti string) error

	// SetClock overrides the time source. Production code never calls
	// this; tests use it to control created_at / expires_at /
	// last_used_at without sleeping. On the interface so handler-
	// level tests don't need to type-assert to *DBStore just to
	// reach the override.
	SetClock(fn func() time.Time)
}

// ErrJTIMismatch fires when a refresh request carries a JTI that does
// not match the session's current_refresh_jti. Either:
//
//	(a) the rightful client already rotated and the attacker is using
//	    the old token (theft), or
//	(b) the attacker rotated first and the rightful client is now
//	    presenting a since-superseded token (still theft, just from
//	    the other side).
//
// In both cases the response is to revoke the whole session.
var ErrJTIMismatch = errors.New("refresh jti mismatch")

// DBStore is the production implementation backed by SQLite via
// database/sql. Pass the same *sql.DB the rest of the API uses — the
// migration creates user_sessions in that database.
type DBStore struct {
	db    *sql.DB
	clock func() time.Time

	// touchCache throttles last_used_at writes per session id. Map
	// access is guarded by touchMu. Entries are never aged out
	// explicitly; revoked sessions stop being queried so their entry
	// just stops getting hit. Worst-case memory is one timestamp per
	// session that has ever been touched in the process lifetime,
	// which is bounded by the size of user_sessions itself.
	touchMu    sync.Mutex
	touchCache map[string]time.Time

	// Deferred touches (WithDeferredTouches), guarded by touchMu.
	deferTouch bool
	touchDelay time.Duration
	touches    touchQueue
}

// NewDBStore wraps a *sql.DB. The store is safe for concurrent use.
func NewDBStore(db *sql.DB) *DBStore {
	return &DBStore{db: db, clock: time.Now, touchCache: make(map[string]time.Time)}
}

// SetClock overrides the time source for tests. Production code should
// never call this.
func (s *DBStore) SetClock(fn func() time.Time) { s.clock = fn }

// Create inserts a new active session row and returns it. ttl sets
// expires_at; pass auth.RefreshTokenTTL for normal logins. user_agent
// and ip are persisted verbatim — caller is responsible for stripping
// any sensitive data and bounding length (250 char cap is enforced
// here as a defensive trim).
func (s *DBStore) Create(ctx context.Context, userID, userAgent, ip string, ttl time.Duration) (*Session, error) {
	return s.create(ctx, s.db, userID, userAgent, ip, ttl)
}

// TransactionCreator stages a session in the same writer transaction that
// confirms the password version. Callers must commit before sending cookies.
type TransactionCreator interface {
	CreateTx(context.Context, *sql.Tx, string, string, string, time.Duration) (*Session, error)
}

func (s *DBStore) CreateTx(ctx context.Context, tx *sql.Tx, userID, userAgent, ip string, ttl time.Duration) (*Session, error) {
	return s.create(ctx, tx, userID, userAgent, ip, ttl)
}

func (s *DBStore) create(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, userID, userAgent, ip string, ttl time.Duration) (*Session, error) {
	if userID == "" {
		return nil, errors.New("user id required")
	}
	if ttl <= 0 {
		return nil, errors.New("ttl must be positive")
	}
	now := s.clock().UTC()
	id, err := newSessionID()
	if err != nil {
		return nil, fmt.Errorf("gen id: %w", err)
	}
	expires := now.Add(ttl)

	const q = `INSERT INTO user_sessions
		(id, user_id, created_at, expires_at, last_used_at, user_agent, ip)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	result, err := db.ExecContext(ctx, q,
		id, userID,
		now.Format(time.RFC3339), expires.Format(time.RFC3339), now.Format(time.RFC3339),
		trimStr(userAgent, 250), trimStr(ip, 64),
	)
	if err != nil {
		return nil, fmt.Errorf("insert session: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nil, errors.New("session insert not acknowledged")
	}
	return &Session{
		ID: id, UserID: userID,
		CreatedAt: now, ExpiresAt: expires, LastUsedAt: now,
		UserAgent: trimStr(userAgent, 250), IP: trimStr(ip, 64),
	}, nil
}

// Get returns the session row by id, including the revoked_at field
// (nil when active). Callers must check Active(now) — Get on its own
// does NOT filter out revoked rows because the middleware needs to
// distinguish "expired" from "revoked" from "never existed" in its
// 401 response code.
func (s *DBStore) Get(ctx context.Context, id string) (*Session, error) {
	const q = `SELECT id, user_id, created_at, expires_at, last_used_at,
		revoked_at, revoked_reason, user_agent, ip, current_refresh_jti
		FROM user_sessions WHERE id = ?`
	row := s.db.QueryRowContext(ctx, q, id)
	return scanSession(row)
}

// ListActiveForUser returns rows where revoked_at IS NULL AND
// expires_at > now, ordered by last_used_at DESC. Used by the
// "Active sessions" UI.
func (s *DBStore) ListActiveForUser(ctx context.Context, userID string) ([]*Session, error) {
	now := s.clock().UTC().Format(time.RFC3339)
	const q = `SELECT id, user_id, created_at, expires_at, last_used_at,
		revoked_at, revoked_reason, user_agent, ip, current_refresh_jti
		FROM user_sessions
		WHERE user_id = ? AND revoked_at IS NULL AND expires_at > ?
		ORDER BY last_used_at DESC`
	rows, err := s.db.QueryContext(ctx, q, userID, now)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	var out []*Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// Revoke flips revoked_at to now and stamps the reason. Idempotent —
// a repeat call updates the timestamp/reason but stays revoked.
func (s *DBStore) Revoke(ctx context.Context, id, reason string) error {
	if id == "" {
		return errors.New("session id required")
	}
	now := s.clock().UTC().Format(time.RFC3339)
	const q = `UPDATE user_sessions
		SET revoked_at = ?, revoked_reason = ?
		WHERE id = ?`
	res, err := s.db.ExecContext(ctx, q, now, reason, id)
	if err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	// Drop the touch-cache entry so a future re-Create at the same
	// id (impossible in practice, but cheap defense) doesn't carry
	// over stale throttling state.
	s.touchMu.Lock()
	delete(s.touchCache, id)
	delete(s.touches.pending, id)
	s.touchMu.Unlock()
	return nil
}

// RevokeWithChange retains Revoke's repeat timestamp/reason behavior while
// reporting only the committed active-to-revoked transition. Notifiers use this
// instead of a racy Get followed by Revoke. The ordinary Store API is unchanged.
func (s *DBStore) RevokeWithChange(ctx context.Context, id, reason string) (bool, error) {
	if id == "" {
		return false, errors.New("session id required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("revoke session: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	now := s.clock().UTC().Format(time.RFC3339)
	result, err := tx.ExecContext(ctx, `UPDATE user_sessions SET revoked_at=?,revoked_reason=? WHERE id=? AND revoked_at IS NULL`, now, reason, id)
	if err != nil {
		return false, fmt.Errorf("revoke session: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed == 0 {
		// Repeat calls may update forensic metadata, but cannot revoke a newly
		// active row without reporting a transition.
		result, err = tx.ExecContext(ctx, `UPDATE user_sessions SET revoked_at=?,revoked_reason=? WHERE id=? AND revoked_at IS NOT NULL`, now, reason, id)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if count == 0 {
			return false, ErrNotFound
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.touchMu.Lock()
	delete(s.touchCache, id)
	delete(s.touches.pending, id)
	s.touchMu.Unlock()
	return changed > 0, nil
}

// RevokeAllForUser flips every active session for the given user.
// Used by password-change and admin force-logout.
func (s *DBStore) RevokeAllForUser(ctx context.Context, userID, reason string) (int64, error) {
	if userID == "" {
		return 0, errors.New("user id required")
	}
	now := s.clock().UTC().Format(time.RFC3339)
	const q = `UPDATE user_sessions
		SET revoked_at = ?, revoked_reason = ?
		WHERE user_id = ? AND revoked_at IS NULL`
	res, err := s.db.ExecContext(ctx, q, now, reason, userID)
	if err != nil {
		return 0, fmt.Errorf("revoke all: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// TouchLastUsed updates last_used_at, throttled to LastUsedThrottle
// per session. Returns nil silently when the cached timestamp says
// we already wrote within the window — that's the throttle contract,
// not a hidden failure. Any actual SQL error propagates.
//
// The middleware calls this on every authed request; making it cheap
// and non-fatal keeps the auth path tight.
func (s *DBStore) TouchLastUsed(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	now := s.clock().UTC()

	s.touchMu.Lock()
	prev, ok := s.touchCache[id]
	if ok && now.Sub(prev) < LastUsedThrottle {
		s.touchMu.Unlock()
		return nil
	}
	s.touchCache[id] = now
	s.touchMu.Unlock()

	if s.deferTouch {
		s.enqueueTouch(id, now)
		return nil
	}

	const q = `UPDATE user_sessions SET last_used_at = ? WHERE id = ? AND revoked_at IS NULL`
	_, err := s.db.ExecContext(ctx, q, now.Format(time.RFC3339), id)
	if err != nil {
		// Roll back the cache entry so the next call retries
		// rather than hiding the previous failure for a minute.
		s.touchMu.Lock()
		if cur, ok := s.touchCache[id]; ok && cur.Equal(now) {
			delete(s.touchCache, id)
		}
		s.touchMu.Unlock()
		return fmt.Errorf("touch last_used: %w", err)
	}
	return nil
}

// RefreshReuseGrace is how long after a rotation the token it consumed may be
// presented once more without being treated as theft. It exists for one
// benign race: two tabs of one browser (or a page replaced mid-refresh)
// share the refresh cookie and send it at the same moment; the first rotates
// the chain, the second arrives carrying the token just rotated away. Both
// requests leave the same browser within milliseconds, so a few seconds
// covers network and server jitter. Keep it short: inside it, a stolen copy
// of the just-consumed token presented by the same client fingerprint gets
// the current chain instead of revoking it. It never applies to an older
// token, to a revoked or expired session, or after the window.
const RefreshReuseGrace = 5 * time.Second

// RefreshReuseGraceMaxUses caps how many reuses one rotation may answer. A
// browser with a handful of tabs racing needs one per tab; anything beyond
// this is not a race and is answered as theft.
const RefreshReuseGraceMaxUses = 4

// RotateOutcome reports what RotateRefreshJtiGrace did.
type RotateOutcome struct {
	// GraceJti is set when the inbound token was not rotated but answered
	// from the reuse grace: it is the session's current jti, and the caller
	// must hand out a refresh token carrying exactly this jti (not the new
	// one it proposed, which was not stored).
	GraceJti string
	// GraceUses is the number of reuses the current rotation has answered,
	// including this one. Zero for an ordinary rotation.
	GraceUses int
}

// RefreshGraceRotator is implemented by stores that support the reuse grace.
// It is separate from Store so test doubles and decorators that do not care
// keep compiling; RotateRefresh falls back to the strict rotation for them.
type RefreshGraceRotator interface {
	RotateRefreshJtiGrace(ctx context.Context, sessionID, expectedJti, newJti, client string) (RotateOutcome, error)
}

// RotateRefresh rotates with the reuse grace when the store supports it and
// strictly otherwise.
func RotateRefresh(ctx context.Context, store Store, sessionID, expectedJti, newJti, client string) (RotateOutcome, error) {
	if g, ok := store.(RefreshGraceRotator); ok {
		return g.RotateRefreshJtiGrace(ctx, sessionID, expectedJti, newJti, client)
	}
	return RotateOutcome{}, store.RotateRefreshJti(ctx, sessionID, expectedJti, newJti)
}

// RefreshClientFingerprint narrows grace to a matching user agent and client
// address. The caller must resolve ip using the server's trusted proxy policy.
// Browsers can share both attributes, so this is only an additional check.
func RefreshClientFingerprint(userAgent, ip string) string {
	sum := sha256.Sum256([]byte(userAgent + "\x00" + ip))
	return hex.EncodeToString(sum[:])
}

// RotateRefreshJti enforces single-use refresh tokens by atomically
// swapping current_refresh_jti from expectedJti to newJti. The query
// requires expectedJti to match the stored value OR the stored value
// to be NULL (which only happens on the very first rotation after
// signIn — Create() leaves current_refresh_jti=NULL). On mismatch we
// return ErrJTIMismatch and the caller revokes the whole session.
// It never applies the reuse grace; see RotateRefreshJtiGrace.
func (s *DBStore) RotateRefreshJti(ctx context.Context, sessionID, expectedJti, newJti string) error {
	_, err := s.rotate(ctx, sessionID, expectedJti, newJti, "", false)
	return err
}

// RotateRefreshJtiGrace is RotateRefreshJti plus the reuse grace. When the
// CAS fails it answers, instead of ErrJTIMismatch, with the session's current
// jti if and only if, in the same write transaction:
//
//   - expectedJti is exactly the jti the last rotation consumed
//     (previous_refresh_jti) — an older token is still theft;
//   - that rotation committed less than RefreshReuseGrace ago;
//   - it was made by the same client fingerprint;
//   - the session is neither revoked nor past expires_at;
//   - fewer than RefreshReuseGraceMaxUses reuses were answered since.
//
// Nothing is rotated on the grace path and expires_at is never touched, so
// the grace cannot extend a session's lifetime.
func (s *DBStore) RotateRefreshJtiGrace(ctx context.Context, sessionID, expectedJti, newJti, client string) (RotateOutcome, error) {
	return s.rotate(ctx, sessionID, expectedJti, newJti, client, true)
}

func (s *DBStore) rotate(ctx context.Context, sessionID, expectedJti, newJti, client string, grace bool) (RotateOutcome, error) {
	// expectedJti MUST be non-empty: every legitimate refresh request
	// carries a JTI from the inbound refresh token (IssueRefreshToken
	// never produces empty), and the previous "empty also passes via
	// IS NULL" code path was a defense-in-depth gap — an attacker
	// sending an empty-jti refresh token shouldn't get a free pass on
	// the very first rotation just because the row hasn't been
	// stamped yet. The IS NULL branch in the SQL still handles the
	// signin-time first-rotation case, but only when the caller
	// supplies a real JTI to compare against.
	if sessionID == "" || expectedJti == "" || newJti == "" {
		return RotateOutcome{}, errors.New("session id, expectedJti, and newJti required")
	}
	// One write transaction (database.Open sets _txlock=immediate, so BEGIN
	// takes the write lock): the CAS, the grace check and the diagnosis all
	// see the same row, and a concurrent rotation cannot slip between them.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RotateOutcome{}, fmt.Errorf("rotate jti: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	// Read the clock after the lock is held, so a request that lost the race
	// never sees a rotation stamped later than its own "now".
	now := s.clock().UTC()
	nowText := now.Format(time.RFC3339)
	var rotatedBy any
	if client != "" {
		rotatedBy = client
	}
	const q = `UPDATE user_sessions
		SET current_refresh_jti = ?,
		    previous_refresh_jti = ?,
		    refresh_rotated_at_ms = ?,
		    refresh_rotated_client = ?,
		    refresh_grace_uses = 0
		WHERE id = ?
		  AND revoked_at IS NULL
		  AND expires_at > ?
		  AND (current_refresh_jti IS NULL OR current_refresh_jti = ?)`
	res, err := tx.ExecContext(ctx, q, newJti, expectedJti, now.UnixMilli(), rotatedBy, sessionID, nowText, expectedJti)
	if err != nil {
		return RotateOutcome{}, fmt.Errorf("rotate jti: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return RotateOutcome{}, fmt.Errorf("rotate jti: %w", err)
	}
	if n == 1 {
		if err := tx.Commit(); err != nil {
			return RotateOutcome{}, fmt.Errorf("rotate jti: commit: %w", err)
		}
		return RotateOutcome{}, nil
	}

	if grace && client != "" {
		// A clock correction can put the last rotation in the future.
		// Only elapsed times in [0, RefreshReuseGrace) qualify.
		var current string
		var uses int
		err := tx.QueryRowContext(ctx, `UPDATE user_sessions
			SET refresh_grace_uses = refresh_grace_uses + 1
			WHERE id = ?
			  AND revoked_at IS NULL
			  AND expires_at > ?
			  AND current_refresh_jti IS NOT NULL
			  AND previous_refresh_jti = ?
			  AND refresh_rotated_client = ?
			  AND refresh_rotated_at_ms > ?
			  AND refresh_rotated_at_ms <= ?
			  AND refresh_grace_uses < ?
			RETURNING current_refresh_jti, refresh_grace_uses`,
			sessionID, nowText, expectedJti, client,
			now.Add(-RefreshReuseGrace).UnixMilli(), now.UnixMilli(), RefreshReuseGraceMaxUses,
		).Scan(&current, &uses)
		switch {
		case err == nil:
			if err := tx.Commit(); err != nil {
				return RotateOutcome{}, fmt.Errorf("rotate jti grace: commit: %w", err)
			}
			return RotateOutcome{GraceJti: current, GraceUses: uses}, nil
		case !errors.Is(err, sql.ErrNoRows):
			return RotateOutcome{}, fmt.Errorf("rotate jti grace: %w", err)
		}
	}

	// Expiry or sign-out can happen while waiting for the write lock.
	// Only a mismatch on a still-active session should trigger revocation.
	var active int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM user_sessions WHERE id = ? AND revoked_at IS NULL AND expires_at > ?`, sessionID, nowText,
	).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return RotateOutcome{}, ErrNotFound
	}
	if err != nil {
		return RotateOutcome{}, fmt.Errorf("rotate jti diagnose: %w", err)
	}
	return RotateOutcome{}, ErrJTIMismatch
}

// rowScanner abstracts *sql.Row and *sql.Rows so scanSession can be
// shared between Get (single row) and ListActiveForUser (many rows).
type rowScanner interface {
	Scan(dest ...any) error
}

func scanSession(r rowScanner) (*Session, error) {
	var sess Session
	var createdAt, expiresAt, lastUsedAt string
	var revokedAt sql.NullString
	var revokedReason, userAgent, ip, currentRefreshJti sql.NullString

	err := r.Scan(
		&sess.ID, &sess.UserID,
		&createdAt, &expiresAt, &lastUsedAt,
		&revokedAt, &revokedReason, &userAgent, &ip, &currentRefreshJti,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("scan session: %w", err)
	}

	// Treat malformed timestamps as data corruption, not a benign
	// zero-time. A row with garbage in revoked_at silently parsing
	// to nil would auth a revoked session; a bad expires_at would
	// hand back a session.Active(now) of false even when the user
	// is fine. Surface it loudly.
	var perr error
	if sess.CreatedAt, perr = time.Parse(time.RFC3339, createdAt); perr != nil {
		return nil, fmt.Errorf("scan session %s: bad created_at %q: %w", sess.ID, createdAt, perr)
	}
	if sess.ExpiresAt, perr = time.Parse(time.RFC3339, expiresAt); perr != nil {
		return nil, fmt.Errorf("scan session %s: bad expires_at %q: %w", sess.ID, expiresAt, perr)
	}
	if sess.LastUsedAt, perr = time.Parse(time.RFC3339, lastUsedAt); perr != nil {
		return nil, fmt.Errorf("scan session %s: bad last_used_at %q: %w", sess.ID, lastUsedAt, perr)
	}
	if revokedAt.Valid {
		t, perr := time.Parse(time.RFC3339, revokedAt.String)
		if perr != nil {
			return nil, fmt.Errorf("scan session %s: bad revoked_at %q: %w", sess.ID, revokedAt.String, perr)
		}
		sess.RevokedAt = &t
	}
	if revokedReason.Valid {
		sess.RevokedReason = revokedReason.String
	}
	if userAgent.Valid {
		sess.UserAgent = userAgent.String
	}
	if ip.Valid {
		sess.IP = ip.String
	}
	if currentRefreshJti.Valid {
		sess.CurrentRefreshJti = currentRefreshJti.String
	}
	return &sess, nil
}

func newSessionID() (string, error) {
	// 32 bytes = 256 bits. The previous 8-byte (64-bit) ID was below
	// the NIST 128-bit minimum for session identifiers: birthday-bound
	// guessing a live session in a busy deployment is plausible (2^32
	// ≈ 4B sessions ⇒ collision near 65k live sessions). 256-bit
	// puts the collision floor astronomically out of reach. The DB
	// column is TEXT so no migration is needed. Audit M22.
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "s_" + hex.EncodeToString(b[:]), nil
}

func trimStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
