package api

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// CLI pairing — a device-code flow (RFC 8628 in spirit) for handing a
// Crewship session to a user's locally-installed CLI: Claude Code,
// Gemini CLI, Codex, OpenCode, Cursor, Factory Droid, or anything we
// add later. The flow:
//
//  1. UI calls /pair/start (authed). Server creates a row in
//     cli_pairings with a fresh 8-char base32 code (human-typeable),
//     status='pending', 10-min TTL. Only the code's SHA-256 is stored;
//     the code itself goes back to the UI and nowhere else.
//
//  2. UI displays the code in a snippet `crewship login --pair --code=…`
//     and polls /pair/poll every ~2 seconds, waiting for the row's
//     status to flip to 'consumed'.
//
//  3. User runs the snippet on the machine where their CLI is
//     installed. The CLI calls /pair/redeem with the code; the
//     endpoint is *unauthenticated* by design — the code itself is
//     the credential, single-use, time-limited. Redeem mints a fresh
//     cli_tokens row and hands back the raw token.
//
//  4. CLI saves the token in ~/.crewship/cli-config.yaml. UI poll sees
//     status='consumed' and advances onboarding.
//
// adapter_hint is *telemetry only*. The backend MUST NOT route on it.
// When adapter #7 ships, the only required change is a new entry in
// lib/cli-adapters.ts on the frontend — zero backend touch.

// pairingCodeTTL is how long an issued code stays valid. 10 minutes
// matches the GitHub device-code default; long enough for an operator
// to switch terminals and run the snippet, short enough that a
// half-completed flow doesn't leave actionable codes lying around.
const pairingCodeTTL = 10 * time.Minute

// pairingCodeAlphabet uses Crockford base32 minus visually ambiguous
// characters (no 0/O, 1/I/L). Operators type these by hand.
const pairingCodeAlphabet = "ABCDEFGHJKMNPQRSTVWXYZ23456789"

// CliPairHandler owns the pair/start, pair/poll, and pair/redeem
// endpoints. Construction is intentionally trivial — every route
// reaches the database directly, no service layer, because the flow
// is small enough to read top-to-bottom in this one file.
type CliPairHandler struct {
	db     *sql.DB
	logger *slog.Logger
	// redeemFailures caps wrong codes sent to /redeem per client, so the
	// code space cannot be walked.
	redeemFailures *pairRedeemLimiter
}

// NewCliPairHandler constructs a CliPairHandler.
func NewCliPairHandler(db *sql.DB, logger *slog.Logger) *CliPairHandler {
	return &CliPairHandler{db: db, logger: logger, redeemFailures: newPairRedeemLimiter()}
}

// Failed-redeem limits. A pending code lives pairingCodeTTL; within one
// window a single client — an IPv4 address or an IPv6 /64, the same
// grouping the sign-in lockout uses — may send pairRedeemMaxFailuresPerIP
// wrong codes. Past that, that client is answered 429 until the window
// rolls over, valid code or not: accepting a valid code from a client that
// is over its limit would let it keep guessing until one hits. Nobody
// else is affected, so a guessing client cannot block anyone else's
// pairing. The one exception is a window in which
// pairRedeemMaxTrackedClients distinct clients have already sent wrong
// codes: then clients not yet tracked are refused as well (see allowed).
//
// There is deliberately no instance-wide refusal: it would let a handful
// of guessing clients stop pairing for everyone. Wrong codes across all
// clients are only counted, and logged once per window when they pass
// pairRedeemFailuresAlarm, so an operator sees a distributed guessing run.
const (
	pairRedeemWindow            = 10 * time.Minute
	pairRedeemMaxFailuresPerIP  = 10
	pairRedeemFailuresAlarm     = 300
	pairRedeemMaxTrackedClients = 10_000
)

type pairRedeemLimiter struct {
	mu          sync.Mutex
	windowStart time.Time
	total       int
	alarmed     bool
	perClient   map[string]int
}

func newPairRedeemLimiter() *pairRedeemLimiter {
	return &pairRedeemLimiter{perClient: map[string]int{}}
}

// roll starts a new window when the current one has passed. Caller holds mu.
func (l *pairRedeemLimiter) roll(now time.Time) {
	if now.Sub(l.windowStart) >= pairRedeemWindow {
		l.windowStart = now
		l.total = 0
		l.alarmed = false
		clear(l.perClient)
	}
}

// allowed reports whether client may try a code now. When the window
// already tracks pairRedeemMaxTrackedClients clients, a client it does
// not track is refused too: its wrong codes could not be counted, so
// letting it through would leave a client spread over enough addresses
// uncapped. That state needs that many distinct clients to send a wrong
// code within one window, and ends when the window rolls over.
func (l *pairRedeemLimiter) allowed(client string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll(now)
	n, tracked := l.perClient[client]
	if !tracked {
		return len(l.perClient) < pairRedeemMaxTrackedClients
	}
	return n < pairRedeemMaxFailuresPerIP
}

// fail records one wrong code from client and reports whether the
// instance-wide count just passed the alarm level.
func (l *pairRedeemLimiter) fail(client string, now time.Time) (alarm bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll(now)
	l.total++
	if _, ok := l.perClient[client]; ok || len(l.perClient) < pairRedeemMaxTrackedClients {
		l.perClient[client]++
	}
	if l.total >= pairRedeemFailuresAlarm && !l.alarmed {
		l.alarmed = true
		return true
	}
	return false
}

// pairingCodeDigest is the stored form of a pairing code. The code is the
// only credential /redeem asks for, so a copy of the database must not
// contain usable ones.
func pairingCodeDigest(code string) string {
	sum := sha256.Sum256([]byte(code))
	return "sha256:" + hex.EncodeToString(sum[:])
}

type pairStartRequest struct {
	AdapterHint string `json:"adapter_hint"`
}

type pairStartResponse struct {
	Code      string `json:"code"`
	ExpiresAt string `json:"expires_at"`
}

// Start creates a new pairing code for the authenticated user.
// POST /api/v1/cli/pair/start
func (h *CliPairHandler) Start(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	// Redemption creates an independent full-role token. A limited bearer
	// must not widen its authority through a pairing code either.
	if AuthKindFromContext(r.Context()) == AuthKindCLIToken && limitedChatToken(r.Context()) {
		replyError(w, http.StatusForbidden, "Tokens with limited scopes cannot create pairing codes. Sign in to pair a CLI.")
		return
	}

	if user.SessionID == "" {
		replyError(w, http.StatusForbidden, "A browser session is required")
		return
	}

	var req pairStartRequest
	// Body is optional — UI may not send anything. ReadJSON tolerates
	// empty body via the existing helper conventions.
	_ = readJSON(r, &req)

	// adapter_hint is stored verbatim if it looks like one of the
	// known adapter keys (letters + underscore + digits), capped at
	// 32 chars to keep the column small. Anything else is logged and
	// stripped — telemetry isn't worth a log-injection vector.
	hint := sanitizeAdapterHint(req.AdapterHint)

	code, err := generatePairingCode(8)
	if err != nil {
		replyInternalError(w, h.logger, "cli pair: generate code", err)
		return
	}

	now := time.Now().UTC()
	expires := now.Add(pairingCodeTTL)
	id := generateCUID()

	if _, err := h.db.ExecContext(r.Context(), `
		INSERT INTO cli_pairings (id, user_id, code, status, adapter_hint, created_at, expires_at, source_session_id)
		VALUES (?, ?, ?, 'pending', ?, ?, ?, ?)`,
		id, user.ID, pairingCodeDigest(code), nullableHint(hint), now.Format(time.RFC3339), expires.Format(time.RFC3339), user.SessionID); err != nil {
		replyInternalError(w, h.logger, "cli pair: insert", err)
		return
	}

	writeJSON(w, http.StatusOK, pairStartResponse{
		Code:      code,
		ExpiresAt: expires.Format(time.RFC3339),
	})
}

type pairPollResponse struct {
	Status      string `json:"status"`
	AdapterHint string `json:"adapter_hint,omitempty"`
	ExpiresAt   string `json:"expires_at"`
}

// Poll reports the status of an outstanding pairing. The caller must
// own the row (user_id match) — otherwise the row is reported as
// 'expired' to avoid leaking the existence of another user's code.
// GET /api/v1/cli/pair/poll?code=XXXX-XXXX
func (h *CliPairHandler) Poll(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	code := normalizePairingCode(r.URL.Query().Get("code"))
	if code == "" {
		replyError(w, http.StatusBadRequest, "code is required")
		return
	}

	var pairingID, status, expiresStr string
	var hint sql.NullString
	// The second candidate is a code stored before codes were hashed; such
	// rows expire within pairingCodeTTL of an upgrade.
	err := h.db.QueryRowContext(r.Context(), `
		SELECT id, status, COALESCE(adapter_hint, ''), expires_at
		FROM cli_pairings WHERE code IN (?, ?) AND user_id = ?`, pairingCodeDigest(code), code, user.ID).Scan(&pairingID, &status, &hint, &expiresStr)
	if errors.Is(err, sql.ErrNoRows) {
		// Don't distinguish "wrong user" from "no such code" — both
		// look like 'expired' to the caller. Avoids using poll as a
		// code-enumeration oracle.
		writeJSON(w, http.StatusOK, pairPollResponse{Status: "expired"})
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "cli pair: poll lookup", err)
		return
	}

	if status == "pending" {
		if expires, err := time.Parse(time.RFC3339, expiresStr); err == nil && time.Now().UTC().After(expires) {
			status = "expired"
			// Best-effort flip so the next poll doesn't keep
			// re-checking a dead row. Filter on user_id + status =
			// 'pending' so a poll racing a successful /redeem can't
			// flip a freshly-consumed row back to 'expired' and
			// strand the UI in the wrong terminal state.
			_, _ = h.db.ExecContext(r.Context(),
				"UPDATE cli_pairings SET status='expired' WHERE id = ? AND user_id = ? AND status = 'pending'",
				pairingID, user.ID)
		}
	}

	resp := pairPollResponse{Status: status, ExpiresAt: expiresStr}
	if hint.Valid {
		resp.AdapterHint = hint.String
	}
	writeJSON(w, http.StatusOK, resp)
}

type pairRedeemRequest struct {
	Code        string `json:"code"`
	AdapterHint string `json:"adapter_hint"`
}

type pairRedeemResponse struct {
	CliToken string `json:"cli_token"`
	UserID   string `json:"user_id"`
	Email    string `json:"email"`
}

// Redeem exchanges a pairing code for a fresh cli_tokens row. The
// endpoint is unauthenticated: the code IS the credential. Single-use
// (CAS to consumed inside a transaction), 10-minute TTL, and wrong codes
// are capped per client (pairRedeemLimiter) so the 30^8 keyspace cannot
// be iterated. The router's per-IP auth bucket
// sits underneath, but at 600 req/min it is no brake on guessing alone.
//
// POST /api/v1/cli/pair/redeem
func (h *CliPairHandler) Redeem(w http.ResponseWriter, r *http.Request) {
	var req pairRedeemRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	code := normalizePairingCode(req.Code)
	if code == "" {
		replyError(w, http.StatusBadRequest, "code is required")
		return
	}
	hint := sanitizeAdapterHint(req.AdapterHint)

	client := lockoutSourceKey(extractIP(r))
	if !h.redeemFailures.allowed(client, time.Now()) {
		replyError(w, http.StatusTooManyRequests, "Too many invalid pairing codes. Wait a few minutes, then start a new pairing.")
		return
	}
	// Every "invalid or expired" answer below counts against the limit.
	refuse := func() {
		if h.redeemFailures.fail(client, time.Now()) {
			h.logger.Warn("cli pair: many invalid pairing codes across clients in this window",
				"failures", pairRedeemFailuresAlarm, "window", pairRedeemWindow)
		}
		replyError(w, http.StatusBadRequest, "Invalid or expired code")
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: begin tx", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	// Lock + validate the pairing row in the transaction. SQLite
	// serializes writers, so the SELECT-then-UPDATE here is safe
	// against a concurrent second redeem.
	// The second candidate is a code stored before codes were hashed; such
	// rows expire within pairingCodeTTL of an upgrade.
	var pairingID, userID, status, expiresStr, sessionExpiresStr string
	err = tx.QueryRowContext(r.Context(), `
		SELECT p.id, p.user_id, p.status, p.expires_at, s.expires_at
        FROM cli_pairings p
        JOIN users u ON u.id = p.user_id AND u.suspended_at IS NULL
        JOIN user_sessions s ON s.id = p.source_session_id AND s.user_id = p.user_id
        WHERE p.code IN (?, ?) AND s.revoked_at IS NULL`, pairingCodeDigest(code), code).Scan(&pairingID, &userID, &status, &expiresStr, &sessionExpiresStr)
	if errors.Is(err, sql.ErrNoRows) {
		refuse()
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: lookup", err)
		return
	}
	if status != "pending" {
		refuse()
		return
	}
	expires, err := time.Parse(time.RFC3339, expiresStr)
	if err != nil || time.Now().UTC().After(expires) {
		refuse()
		return
	}

	// Check the source session in the same transaction as consumption and
	// minting. Unknown legacy provenance, logout, revocation and corrupt
	// expiry must never be exchanged for a new credential.
	sessionExpires, err := time.Parse(time.RFC3339, sessionExpiresStr)
	if err != nil || !time.Now().UTC().Before(sessionExpires) {
		refuse()
		return
	}

	// Mint the CLI token — same shape as the bootstrap path. 32 bytes
	// = 256-bit entropy, matching CLITokenHandler.Create (Patch J) and
	// the Bootstrap path (Patch M6). Pre-M6 this minted 20-byte
	// tokens, an inconsistency the dev1 8084 A/B run surfaced.
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: rand", err)
		return
	}
	cliToken := cliTokenPrefix + hex.EncodeToString(tokenBytes)
	tokenHash := sha256.Sum256([]byte(cliToken))
	tokenHashHex := hex.EncodeToString(tokenHash[:])
	tokenID := generateCUID()
	now := time.Now().UTC().Format(time.RFC3339)

	tokenName := "pair"
	if hint != "" {
		tokenName = "pair-" + strings.ToLower(hint)
	}

	// Consume the pairing row FIRST and require exactly one updated
	// row. Two concurrent redeems both pass the earlier SELECT, but
	// only one's UPDATE … WHERE status='pending' affects a row — the
	// loser sees rowsAffected==0 and bails before inserting a second
	// valid cli_tokens row for the same code. Identical race-protection
	// pattern as the password-reset flow.
	updRes, err := tx.ExecContext(r.Context(), `
		UPDATE cli_pairings SET status='consumed', consumed_at=?, adapter_hint=COALESCE(?, adapter_hint)
		WHERE id = ? AND status='pending'`,
		now, nullableHint(hint), pairingID)
	if err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: mark consumed", err)
		return
	}
	affected, _ := updRes.RowsAffected()
	if affected != 1 {
		refuse()
		return
	}

	tokenResult, err := tx.ExecContext(r.Context(), `
		INSERT INTO cli_tokens (id, user_id, name, token_hash, tier, created_at)
		VALUES (?, ?, ?, ?, 'STANDARD', ?)`,
		tokenID, userID, tokenName, tokenHashHex, now)
	if err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: insert cli_token", err)
		return
	}

	if err := auditCLITokenTx(r.Context(), tx, userID, tokenID, "auth.cli_token_created"); err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: audit", err)
		return
	}
	if err := ackCLITokenMutationTx(r.Context(), tx, tokenResult, tokenID, userID, nil); err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: acknowledge", err)
		return
	}

	var email string
	if err := tx.QueryRowContext(r.Context(), "SELECT email FROM users WHERE id = ?", userID).Scan(&email); err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: lookup user", err)
		return
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "cli pair redeem: commit", err)
		return
	}

	h.logger.Info("cli pair redeemed", "user_id", userID, "adapter_hint", hint)
	writeJSON(w, http.StatusOK, pairRedeemResponse{
		CliToken: cliToken,
		UserID:   userID,
		Email:    email,
	})
}

// generatePairingCode returns an XXXX-XXXX style human-typeable code
// of (length) total alphabet chars (i.e. length=8 yields 8 chars
// formatted as 4-4). Uses Crockford-ish base32 minus 0/O/1/I/L for
// fewer typo reports.
func generatePairingCode(n int) (string, error) {
	buf := make([]byte, 0, n)
	// Rejection sampling: only bytes below the largest multiple of the
	// alphabet size map onto it, so every symbol is equally likely.
	limit := byte(256 / len(pairingCodeAlphabet) * len(pairingCodeAlphabet))
	rb := make([]byte, n)
	for len(buf) < n {
		if _, err := rand.Read(rb); err != nil {
			return "", err
		}
		for _, b := range rb {
			if b < limit && len(buf) < n {
				buf = append(buf, pairingCodeAlphabet[int(b)%len(pairingCodeAlphabet)])
			}
		}
	}
	// 4-4 split for legibility. Higher lengths could grow the
	// pattern (4-4-4) but 8 is plenty: 30^8 ≈ 6.5e11 keyspace, with
	// a 10-min TTL and a hard cap on wrong codes at /redeem.
	if n == 8 {
		return string(buf[:4]) + "-" + string(buf[4:]), nil
	}
	return string(buf), nil
}

// normalizePairingCode uppercases the input and strips dashes/spaces
// so the user can type "k3f9 x2nm" or "k3f9-x2nm" or "K3F9X2NM" and
// hit the same row.
func normalizePairingCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	if len(s) != 8 {
		return ""
	}
	// Re-insert the canonical dash so the DB lookup matches the
	// stored format.
	return s[:4] + "-" + s[4:]
}

// sanitizeAdapterHint allows only [A-Z_0-9] up to 32 chars. Anything
// else is dropped to avoid log-injection or sketchy values landing
// in the column. *Strictly* telemetry — read by nobody but a future
// usage dashboard.
func sanitizeAdapterHint(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if len(s) > 32 {
		s = s[:32]
	}
	for _, r := range s {
		if !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return ""
		}
	}
	return s
}

// nullableHint turns "" into a SQL NULL, anything else into the
// trimmed string. Avoids storing empty strings that would mis-read
// later as "set but blank."
func nullableHint(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}
