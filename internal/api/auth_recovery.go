package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/mailer"
)

// resetTokenTTL is how long a password-reset link stays valid. 30 min
// matches GitHub/Gitea/Linear; long enough that a user can switch to
// their email client, short enough that a leaked link goes cold fast.
const resetTokenTTL = 30 * time.Minute

// RecoveryHandler owns the email-based password recovery surface
// (Forgot + Reset). The shell-level recovery path lives in
// cmd/crewship/cmd_admin.go and bypasses everything here — it writes
// directly to the DB. This handler exists for the *secondary* flow:
// non-admin users who don't have shell access.
//
// The handler always returns 200 from /forgot regardless of whether
// the email matches a real user, so the endpoint cannot be used to
// enumerate accounts. Real-vs-fake behavior is signaled only by the
// presence of an email in the user's inbox.
type RecoveryHandler struct {
	db       *sql.DB
	logger   *slog.Logger
	mail     mailer.Mailer
	sessions sessions.Store
	// streams closes open CLI-token streams after a committed reset. Nil in
	// handler-only tests; the router wires the middleware's registry.
	streams *auth.StreamCredentials
	// hashPassword is bcrypt.GenerateFromPassword; a field so tests can observe
	// when it runs.
	hashPassword func(password []byte, cost int) ([]byte, error)
	// resetSlot admits one redemption at a time from the token check to the
	// commit. Hashing happens before the token is spent, so without it one link
	// sent many times in parallel would buy a bcrypt per request.
	resetSlot chan struct{}
	// publicBase is the validated CREWSHIP_PUBLIC_URL from env, parsed
	// once at construction. Nil when the env var is unset. Used as the
	// authoritative origin for reset links — never falls back to
	// r.Host, which would be Host-header-injection-controllable by
	// the attacker (POST /forgot with a Host header pointing at evil.com
	// would otherwise mail the victim a working reset link that lands
	// on evil.com's listener).
	publicBase *url.URL
	// validator signs the login-device cookie a successful reset hands
	// out. Nil (handler-only tests) skips the cookie.
	validator *auth.JWTValidator
	// mailWG tracks the /forgot work that runs after the response, so
	// tests and shutdown have something to join on (WaitForPendingMail).
	// bgMu and closing keep mailWG.Add from racing the shutdown Wait:
	// once StopBackground ran, work runs inline instead.
	mailWG  sync.WaitGroup
	bgMu    sync.Mutex
	closing bool
	// mailTimes holds recent reset-mail times per user id for the
	// per-account limit (allowResetMail).
	mailLimitMu sync.Mutex
	mailTimes   map[string][]time.Time
}

// WaitForPendingMail blocks until every reset started by Forgot has
// finished. Only tests and shutdown need it; request handlers must never
// call it (that would put the mailer back on the request path).
func (h *RecoveryHandler) WaitForPendingMail() { h.mailWG.Wait() }

// StopBackground makes later /forgot work run on the request instead of a
// tracked goroutine, so nothing is added to mailWG once shutdown has
// started waiting on it.
func (h *RecoveryHandler) StopBackground() {
	h.bgMu.Lock()
	h.closing = true
	h.bgMu.Unlock()
}

// NewRecoveryHandler constructs a RecoveryHandler. The mailer may be
// mailer.Disabled{} — in that case /forgot still returns 200 (no
// enumeration) but no email is sent and the user must use CLI
// recovery. The sessions store is used to invalidate all active
// sessions after a successful reset.
//
// CREWSHIP_PUBLIC_URL is read once here. If it's set but malformed
// we refuse to mint reset tokens (logged at every /forgot call) —
// far better than silently shipping broken links. If it's unset and
// a mailer is configured, we also refuse to send: there's no safe
// way to build an origin without it, and r.Host is attacker-tainted.
func NewRecoveryHandler(db *sql.DB, logger *slog.Logger, mail mailer.Mailer, sessionsStore sessions.Store) *RecoveryHandler {
	if sessionsStore == nil {
		sessionsStore = sessions.NewDBStore(db)
	}
	h := &RecoveryHandler{
		db: db, logger: logger, mail: mail, sessions: sessionsStore,
		hashPassword: bcrypt.GenerateFromPassword, resetSlot: make(chan struct{}, 1),
	}

	raw := strings.TrimSpace(os.Getenv("CREWSHIP_PUBLIC_URL"))
	if raw == "" {
		if mail != nil && mail.Configured() {
			logger.Warn("CREWSHIP_PUBLIC_URL is unset; password-reset emails will be skipped to prevent Host-header injection. Set CREWSHIP_PUBLIC_URL to your public origin (e.g. https://crewship.example.com).")
		}
		return h
	}
	u, err := parsePublicBase(raw)
	if err != nil {
		logger.Error("CREWSHIP_PUBLIC_URL is malformed; password-reset emails will be skipped. Fix it to a fully-qualified http(s) URL with scheme + host.",
			"value", raw, "parse_err", err)
		return h
	}
	h.publicBase = u
	return h
}

// parsePublicBase reads the public origin that links in e-mails start with.
// Path, query and fragment are dropped: only the origin is needed.
func parsePublicBase(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("an http(s) URL with a host is required")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

type forgotRequest struct {
	Email string `json:"email"`
}

// Forgot starts a password-reset by issuing a single-use token if the
// email matches a user AND a mailer transport is configured. The
// response shape is identical in all cases (200 + same JSON) so the
// endpoint can't be used to enumerate accounts.
//
// The response goes out before any of that work. Looking the address
// up, minting the token and sending the mail all happen afterwards on a
// tracked background goroutine, so a known and an unknown address do the
// same work before the reply and take the same time to get it.
//
// POST /api/v1/auth/forgot
func (h *RecoveryHandler) Forgot(w http.ResponseWriter, r *http.Request) {
	var req forgotRequest
	if err := readJSON(r, &req); err != nil {
		// Even malformed JSON gets the no-enumeration 200 so a
		// distinguishing 400 doesn't become a side channel.
		h.writeForgotResponse(w)
		return
	}

	// Preserve the exact spelling for legacy accounts that differ only by case.
	email := strings.TrimSpace(req.Email)
	if !emailRegex.MatchString(email) {
		h.writeForgotResponse(w)
		return
	}

	h.writeForgotResponse(w)
	h.runInBackground(r.Context(), func(ctx context.Context) { h.issueReset(ctx, email) })
}

// Reset mails per account: at least forgotMailGap apart and at most
// forgotMailsPerHour in any hour, so /forgot cannot be used to flood one
// person's inbox. Requests over the limit get the same 200 and no mail.
const (
	forgotMailGap      = time.Minute
	forgotMailsPerHour = 5
)

// allowResetMail records a reset mail for userID at now and reports
// whether it is within the per-account limits.
func (h *RecoveryHandler) allowResetMail(userID string, now time.Time) bool {
	h.mailLimitMu.Lock()
	defer h.mailLimitMu.Unlock()
	if h.mailTimes == nil {
		h.mailTimes = map[string][]time.Time{}
	}
	recent := h.mailTimes[userID][:0]
	for _, t := range h.mailTimes[userID] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	if len(recent) >= forgotMailsPerHour || (len(recent) > 0 && now.Sub(recent[len(recent)-1]) < forgotMailGap) {
		h.mailTimes[userID] = recent
		return false
	}
	h.mailTimes[userID] = append(recent, now)
	// Bound the map: drop accounts with nothing in the last hour.
	if len(h.mailTimes) > 10_000 {
		for id, ts := range h.mailTimes {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= time.Hour {
				delete(h.mailTimes, id)
			}
		}
	}
	return true
}

// issueReset is the part of /forgot that runs after the response: look the
// address up, mint a token and mail the link. Every outcome is only
// logged; the caller has its answer already.
func (h *RecoveryHandler) issueReset(ctx context.Context, email string) {
	// The lookup tolerates accounts whose address was stored with the
	// case it was typed in, and from here on the stored address is what
	// the token and the mail are bound to.
	var userID, fullName, storedEmail string
	var suspended bool
	found, err := lookupUserByEmail(ctx, h.db,
		"SELECT id, COALESCE(full_name, ''), email, suspended_at IS NOT NULL FROM users", email, &userID, &fullName, &storedEmail, &suspended)
	if err != nil {
		h.logger.Error("forgot password: lookup failed", "error", err)
		return
	}
	if !found {
		h.logger.Info("forgot password: no user for email", "email_hash", emailHashShort(email))
		return
	}

	// A suspended account is opened by an instance administrator, and a
	// password chosen before that would be waiting for the day they do.
	if suspended {
		h.logger.Info("forgot password: account suspended, not sending", "user_id", userID)
		return
	}

	// If no mailer is wired, log and bail. Operators see in logs that
	// they need to either configure RESEND_API_KEY or tell their users
	// to use CLI recovery.
	if !h.mail.Configured() {
		h.logger.Info("forgot password: mailer disabled, skipping send; admin must use `crewship admin reset-password`",
			"email_hash", emailHashShort(email))
		return
	}

	// CREWSHIP_PUBLIC_URL must be set + valid to build a trustworthy
	// reset link. Without it we'd have to fall back to r.Host, which
	// an attacker can poison with a forged Host header to redirect
	// the reset link onto their own domain.
	if h.publicBase == nil {
		h.logger.Error("forgot password: CREWSHIP_PUBLIC_URL unset or malformed, refusing to mint token",
			"email_hash", emailHashShort(email))
		return
	}

	if !h.allowResetMail(userID, time.Now()) {
		h.logger.Warn("forgot password: per-account mail limit reached, not sending", "user_id", userID)
		return
	}

	// Mint a 32-byte raw token (the secret that goes in the email),
	// store only its SHA256 hash so a DB leak doesn't trivially
	// produce working reset links.
	rawToken, err := generateResetToken()
	if err != nil {
		h.logger.Error("forgot password: token gen failed", "error", err)
		return
	}
	tokenHash := hashResetToken(rawToken)
	expires := time.Now().UTC().Add(resetTokenTTL).Format(time.RFC3339)

	// Replace any prior reset token for this email atomically. Two
	// concurrent /forgot calls for the same email used to be able to
	// interleave (A: DELETE, B: DELETE, A: INSERT, B: INSERT) and
	// leave two live password_reset rows — breaking the
	// "newest request invalidates the old one" contract. SQLite
	// serializes writes inside a single tx so the second caller's
	// DELETE observes the loser's INSERT and produces a clean handoff.
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.logger.Error("forgot password: begin tx", "error", err)
		return
	}
	rollback := true
	defer func() {
		if rollback {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM verification_tokens WHERE identifier = ? AND purpose = 'password_reset'", storedEmail); err != nil {
		h.logger.Warn("forgot password: cleanup prior tokens", "error", err)
		return
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO verification_tokens (identifier, token, expires, purpose)
		VALUES (?, ?, ?, 'password_reset')`,
		storedEmail, tokenHash, expires); err != nil {
		h.logger.Error("forgot password: insert token", "error", err)
		return
	}
	if err := tx.Commit(); err != nil {
		h.logger.Error("forgot password: commit token swap", "error", err)
		return
	}
	rollback = false

	link := h.buildResetURL(rawToken)
	sendCtx, cancel := context.WithTimeout(ctx, accountMailSendTimeout)
	defer cancel()
	if err := h.mail.Send(sendCtx, mailer.Message{
		To:      storedEmail,
		Subject: "Reset your Crewship password",
		HTML:    resetEmailHTML(fullName, link),
		Text:    resetEmailText(fullName, link),
	}); err != nil {
		// The user already saw the generic 200. They can retry or use
		// the CLI fallback. We deliberately do not roll back the token
		// insert: if the transport is rate-limited transiently, a retry
		// within 30 min may still go out.
		h.logger.Error("forgot password: mailer send failed", "error", err, "email_hash", emailHashShort(storedEmail))
	}
}

// runInBackground runs fn on a detached, tracked goroutine. The context
// drops the request's cancellation (the request is over by the time fn
// runs). A panic is logged, never allowed to take the server down.
func (h *RecoveryHandler) runInBackground(ctx context.Context, fn func(context.Context)) {
	h.bgMu.Lock()
	if h.closing {
		h.bgMu.Unlock()
		h.runGuarded(ctx, fn)
		return
	}
	h.mailWG.Add(1)
	h.bgMu.Unlock()
	bg := context.WithoutCancel(ctx)
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		defer h.mailWG.Done()
		h.runGuarded(bg, fn)
	}()
}

// runGuarded runs fn and logs a panic instead of letting it take the
// server down.
func (h *RecoveryHandler) runGuarded(ctx context.Context, fn func(context.Context)) {
	defer func() {
		if p := recover(); p != nil {
			h.logger.Error("forgot password: background work panicked", "panic", p)
		}
	}()
	fn(ctx)
}

// writeForgotResponse writes the no-enumeration response. Single helper
// so every code path returns byte-for-byte the same body.
func (h *RecoveryHandler) writeForgotResponse(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "If an account exists for that email and email is configured on this server, a reset link has been sent. Self-hosted administrators without email configured should run `crewship admin reset-password` on the server.",
	})
}

type resetRequest struct {
	Token    string `json:"token"`
	Password string `json:"new_password"`
}

// errResetTokenInvalid covers an unknown token and one whose account is gone;
// errResetTokenExpired a token past its expiry. Callers answer both the same.
var (
	errResetTokenInvalid = errors.New("reset token invalid")
	errResetTokenExpired = errors.New("reset token expired")
	// errResetTokenClaimed is a setup token for an account somebody
	// already controls. Answered like an invalid token; the token is
	// deleted.
	errResetTokenClaimed = errors.New("setup token for a claimed account")
)

// resetTokenUser resolves a live token to the account it resets.
//
// account_setup is accepted alongside password_reset: both redeem to
// "prove you hold this one-time secret, then set a password". They
// differ only in lifetime and in who initiated them, so keeping two
// redemption paths would be duplicate code with one of them
// under-tested.
//
// The authorization gate is the parameterized lookup: a row only comes
// back when the SHA-256 of the supplied token matches a stored hash. The
// token column carries the full 256-bit hash, so there is no separate
// hash field on the row to constant-time compare against.
func resetTokenUser(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tokenHash string) (string, error) {
	var email, purpose, expiresStr string
	err := q.QueryRowContext(ctx, `
		SELECT identifier, purpose, expires FROM verification_tokens
		WHERE token = ? AND purpose IN ('password_reset', 'account_setup')`, tokenHash).Scan(&email, &purpose, &expiresStr)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errResetTokenInvalid
	}
	if err != nil {
		return "", err
	}
	expires, err := time.Parse(time.RFC3339, expiresStr)
	if err != nil || time.Now().UTC().After(expires) {
		return "", errResetTokenExpired
	}
	var userID string
	var suspended bool
	if err := q.QueryRowContext(ctx, "SELECT id, suspended_at IS NOT NULL FROM users WHERE email = ?", email).Scan(&userID, &suspended); err != nil {
		return "", errResetTokenInvalid
	}
	// Suspended after the link went out.
	if suspended {
		return "", errResetTokenInvalid
	}
	// A setup link exists to let someone claim an account nobody controls
	// yet. Once somebody does (a password, a linked login or a verified
	// address), the link is no longer a setup link but a password reset
	// that nobody asked for, so it is spent. Issuing already refuses
	// claimed accounts; this closes the window between issue and use.
	if purpose == "account_setup" {
		claimed, err := accountClaimedTx(ctx, q, userID)
		if err != nil {
			return "", err
		}
		if claimed {
			return "", errResetTokenClaimed
		}
	}
	return userID, nil
}

// invalidateRecoveryTokensTx deletes every outstanding password-reset and
// account-setup token of userID. Run whenever the password is set by
// someone who proved control of the account, so no older link can set it
// again afterwards.
//
// A token belongs to the account whose stored address equals its
// identifier exactly — the same rule resetTokenUser redeems by — so the
// match is exact: a case-insensitive one could also take the tokens of a
// second legacy account whose address differs only in case.
func invalidateRecoveryTokensTx(ctx context.Context, tx *sql.Tx, userID string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM verification_tokens
		 WHERE purpose IN ('password_reset', 'account_setup')
		   AND identifier = (SELECT email FROM users WHERE id = ?)`, userID)
	return err
}

// replyResetTokenError answers a failed token check with the one generic
// message, or a 500 when the check itself could not run.
func (h *RecoveryHandler) replyResetTokenError(w http.ResponseWriter, err error) {
	if errors.Is(err, errResetTokenInvalid) || errors.Is(err, errResetTokenExpired) || errors.Is(err, errResetTokenClaimed) {
		replyError(w, http.StatusBadRequest, "Invalid or expired token")
		return
	}
	replyInternalError(w, h.logger, "reset password: token lookup", err)
}

// Reset consumes a single-use token issued by Forgot and sets a new
// password. On success, every active session for the user is revoked
// so a stolen session cookie can't outlive the reset.
//
// POST /api/v1/auth/reset
func (h *RecoveryHandler) Reset(w http.ResponseWriter, r *http.Request) {
	var req resetRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if len(req.Password) < 8 {
		replyError(w, http.StatusBadRequest, "Password must be at least 8 characters")
		return
	}
	if req.Token == "" {
		replyError(w, http.StatusBadRequest, "Token is required")
		return
	}

	tokenHash := hashResetToken(req.Token)

	select {
	case h.resetSlot <- struct{}{}:
		defer func() { <-h.resetSlot }()
	case <-r.Context().Done():
		replyInternalError(w, h.logger, "reset password: wait for turn", r.Context().Err())
		return
	}

	// Only a live token for an existing account earns the bcrypt below.
	if _, err := resetTokenUser(r.Context(), h.db, tokenHash); err != nil {
		if errors.Is(err, errResetTokenExpired) || errors.Is(err, errResetTokenClaimed) {
			// Best-effort sweep of the dead token.
			if _, dbErr := h.db.ExecContext(r.Context(),
				"DELETE FROM verification_tokens WHERE token = ?", tokenHash); dbErr != nil {
				h.logger.Warn("reset password: cleanup expired token", "error", dbErr)
			}
		}
		h.replyResetTokenError(w, err)
		return
	}

	// Hash before opening the transaction: BeginTx takes the database's single
	// write lock, and bcrypt is slow on purpose.
	hashed, err := h.hashPassword([]byte(req.Password), bcryptCost)
	if err != nil {
		replyInternalError(w, h.logger, "reset password: hash failed", err)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "reset password: begin tx", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	// The check above is stale by now: the token may have expired, been
	// replaced by a newer /forgot or been spent by another process.
	userID, err := resetTokenUser(r.Context(), tx, tokenHash)
	if err != nil {
		if errors.Is(err, errResetTokenClaimed) {
			// Spend the dead setup link with the refusal.
			if _, dbErr := tx.ExecContext(r.Context(),
				"DELETE FROM verification_tokens WHERE token = ?", tokenHash); dbErr == nil {
				_ = tx.Commit()
			}
		}
		h.replyResetTokenError(w, err)
		return
	}
	delRes, err := tx.ExecContext(r.Context(),
		"DELETE FROM verification_tokens WHERE token = ?", tokenHash)
	if err != nil {
		replyInternalError(w, h.logger, "reset password: delete token", err)
		return
	}
	if deleted, _ := delRes.RowsAffected(); deleted != 1 {
		replyError(w, http.StatusBadRequest, "Invalid or expired token")
		return
	}

	// Update password and clear any active brute-force lockout state.
	// The two are tied: if you can prove possession of the email
	// (via the reset link), the lockout that protected you from
	// password-guessing is no longer relevant.
	if _, err := tx.ExecContext(r.Context(), `
		UPDATE users
		SET hashed_password = ?, failed_login_count = 0, locked_until = NULL, last_failed_login_at = NULL, updated_at = ?
		WHERE id = ?`, string(hashed), now, userID); err != nil {
		replyInternalError(w, h.logger, "reset password: update user", err)
		return
	}

	if err := acknowledgePasswordTx(r.Context(), tx, userID, string(hashed)); err != nil {
		replyInternalError(w, h.logger, "reset password: acknowledge", err)
		return
	}
	// Every other reset or setup link for the account dies with this one:
	// a setup link sent out earlier must not reset the password the user
	// has just chosen, and neither must a reset requested in the meantime.
	if err := invalidateRecoveryTokensTx(r.Context(), tx, userID); err != nil {
		replyInternalError(w, h.logger, "reset password: invalidate recovery tokens", err)
		return
	}

	ids, notify, err := passwordSessionsTx(r.Context(), tx, h.sessions, userID, "")
	if err != nil {
		replyInternalError(w, h.logger, "reset password: revoke sessions", err)
		return
	}
	// Account recovery also stops accepted Guest-published runs, unlike a
	// voluntary password change, which is treated like logout.
	if err := MarkAccessRevokedTx(r.Context(), tx, userID); err != nil {
		replyInternalError(w, h.logger, "reset password: access revocation marker", err)
		return
	}
	tokenIDs, err := RevokeRecoveryCLITokensTx(r.Context(), tx, userID, userID, now)
	if err != nil {
		replyPasswordAuditError(w, h.logger, "reset password: revoke cli tokens", err)
		return
	}
	// The reset itself grants access, so its record never falls back: a
	// broken chain tail refuses here and rolls the whole reset back (503).
	if err := auditPasswordTx(r.Context(), tx, userID, "auth.password_reset", now, len(ids), len(tokenIDs)); err != nil {
		replyPasswordAuditError(w, h.logger, "reset password: audit", err)
		return
	}
	if err := acknowledgePasswordSessions(r.Context(), tx, userID, string(hashed), "", ids); err != nil {
		replyInternalError(w, h.logger, "reset password: final acknowledge", err)
		return
	}
	var proofs int
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM verification_tokens WHERE token=?`, tokenHash).Scan(&proofs); err != nil {
		replyInternalError(w, h.logger, "reset password: acknowledge proof", err)
		return
	}
	if proofs != 0 {
		replyInternalError(w, h.logger, "reset password: acknowledge proof", errors.New("reset proof survived mutation"))
		return
	}

	if err := acknowledgePasswordRecoveryTx(r.Context(), tx, userID); err != nil {
		replyInternalError(w, h.logger, "reset password: acknowledge lockout", err)
		return
	}
	if err := ackCLITokenRevocationsTx(r.Context(), tx, tokenIDs, userID, now); err != nil {
		replyInternalError(w, h.logger, "reset password: acknowledge cli tokens", err)
		return
	}
	if err := acknowledgeNoCLITokensTx(r.Context(), tx, userID); err != nil {
		replyInternalError(w, h.logger, "reset password: acknowledge cli tokens", err)
		return
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "reset password: commit", err)
		return
	}
	// The reset cleared the account-wide counter in the transaction; the
	// per-source locks that sit beside it go too.
	clearSourceLockouts(h.db, userID)
	// The reset retired every device cookie of the account; the browser
	// that holds the reset link gets one for the new password.
	if h.validator != nil {
		if err := setLoginDeviceCookie(w, r, h.validator, userID, string(hashed), time.Now()); err != nil {
			h.logger.Warn("login device cookie not issued", "user_id", userID, "error", err)
		}
	}
	if notify != nil {
		notify()
	}
	if len(tokenIDs) > 0 && h.streams != nil {
		h.streams.NotifyTokensRevoked(userID)
	}

	h.logger.Info("password reset succeeded", "user_id", userID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// generateResetToken returns a hex-encoded 32-byte random token. The
// raw value is what goes in the email link; only its hash is stored
// in the DB.
func generateResetToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("rand.Read: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// hashResetToken returns the SHA256 hex of the raw token. Constant
// across callers so /reset's lookup matches /forgot's insert.
func hashResetToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// emailHashShort returns a short SHA256 prefix of the email for log
// correlation without revealing the email itself in plaintext logs.
func emailHashShort(email string) string {
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:])[:12]
}

// buildResetURL composes the URL that lands in the reset email using
// the validated origin from CREWSHIP_PUBLIC_URL. /forgot's caller has
// already confirmed h.publicBase != nil; we keep a defensive nil check
// here so a wiring bug fails loudly instead of producing
// "://reset-password?token=…".
func (h *RecoveryHandler) buildResetURL(rawToken string) string {
	if h.publicBase == nil {
		return ""
	}
	u := *h.publicBase
	u.Path = "/reset-password"
	q := u.Query()
	q.Set("token", rawToken)
	u.RawQuery = q.Encode()
	return u.String()
}

func resetEmailHTML(name, link string) string {
	displayName := name
	if displayName == "" {
		displayName = "there"
	}
	// Escape both the name and link before interpolation. full_name
	// is user-controlled DB state — a crafted display name would
	// otherwise inject HTML into the email body (image tags pulling
	// from attacker domains for read-receipts, fake "click here" CTAs
	// pointing elsewhere, etc.). link comes from CREWSHIP_PUBLIC_URL
	// which we validate at startup, but escaping it costs nothing and
	// defends against a future code path that builds links from less
	// trusted state.
	safeName := html.EscapeString(displayName)
	safeLink := html.EscapeString(link)
	return fmt.Sprintf(`<!doctype html>
<html><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;max-width:560px;margin:0 auto;padding:32px;color:#18181b;">
<h2 style="margin:0 0 16px 0;font-size:20px;">Reset your Crewship password</h2>
<p>Hi %s,</p>
<p>Someone (hopefully you) requested a password reset for your Crewship account. Click the button below within 30 minutes to choose a new password.</p>
<p style="margin:24px 0;"><a href="%s" style="display:inline-block;background:#2563eb;color:#fff;padding:12px 20px;border-radius:6px;text-decoration:none;font-weight:600;">Reset password</a></p>
<p style="color:#71717a;font-size:13px;">If you didn't request this, you can ignore this email — your password won't change. The link will expire on its own.</p>
<p style="color:#71717a;font-size:13px;">Or copy this URL into your browser:<br><code style="word-break:break-all;">%s</code></p>
</body></html>`, safeName, safeLink, safeLink)
}

func resetEmailText(name, link string) string {
	displayName := name
	if displayName == "" {
		displayName = "there"
	}
	return fmt.Sprintf(`Hi %s,

Someone (hopefully you) requested a password reset for your Crewship account.

Open this link within 30 minutes to choose a new password:

%s

If you didn't request this, ignore this email. Your password won't change.`, displayName, link)
}
