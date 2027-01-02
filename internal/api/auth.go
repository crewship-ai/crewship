package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper/governance"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/retention"
)

// AuthHandler provides user authentication endpoints including signup, login, and WebSocket token exchange.
type AuthHandler struct {
	db                *sql.DB
	logger            *slog.Logger
	validator         *auth.JWTValidator
	sessions          sessions.Store
	allowSignup       bool
	invitationJournal journal.Emitter
	license           *license.License

	// mail carries the out-of-band half of the de-enumerated signup:
	// the "you already have an account" notice. Optional — nil (tests)
	// and mailer.Disabled{} (no transport configured) both degrade to
	// a log line, never to a different HTTP response. Wired by
	// NewRouter alongside the recovery handler's mailer.
	mail mailer.Mailer

	// mailWG tracks the detached collision notices. The send is
	// deliberately NOT on the request path (see notifyExistingAccount),
	// which leaves nothing for a test — or a future graceful shutdown —
	// to join on; this is that join point.
	mailWG sync.WaitGroup

	// Only server startup can arm first-admin setup.
	bootstrapMu sync.Mutex
	bootstrap   bootstrapToken
}

// NewAuthHandler creates an AuthHandler with the given dependencies and signup configuration.
// sessionsStore must back user_sessions (migration v63).
func NewAuthHandler(db *sql.DB, logger *slog.Logger, validator *auth.JWTValidator, sessionsStore sessions.Store, allowSignup bool) *AuthHandler {
	return &AuthHandler{db: db, logger: logger, validator: validator, sessions: sessionsStore, allowSignup: allowSignup}
}

// setSessionCookies creates a fresh user_sessions row and writes the
// matching access + refresh cookies. Used by signup; the credentials
// callback in nextauth.go has its own copy because it needs to share
// the cookie-name helpers with the rest of the NextAuth surface.
//
// IMPORTANT: ctx must NOT be tied to the request lifetime when called
// after a database commit. If the client disconnects between
// tx.Commit() and sessions.Create(), an r.Context() here would surface
// as context.Canceled, the caller's err-path runs cleanupOrphanedSignup,
// and the freshly-committed user/workspace gets deleted right after
// signup. Pass a background-derived context with a short timeout
// instead — the signup is already on disk, the only thing we still
// owe the client is the cookie write, and nothing useful comes from
// abandoning that work just because the TCP connection went away.
//
// A browser names its slot (browserSignIn): the session then opens only if no
// other sign-in of this browser came first.
func (h *AuthHandler) setSessionCookies(ctx context.Context, w http.ResponseWriter, r *http.Request, userID, fullName, email string, browser *browserSignIn) error {
	if h.sessions == nil {
		return errSessionsStoreUnconfigured
	}
	if browser != nil {
		tx, err := h.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck // no-op after the commit
		access, refresh, announce, err := NewNextAuthHandler(h.db, h.logger, h.validator, h.sessions).
			openBrowserSessionTx(r.WithContext(ctx), tx, signinIdentity{userID: userID, fullName: fullName, email: email}, browser, time.Now())
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		announce()
		setAuthCookies(w, r, access, refresh)
		return nil
	}
	sess, err := h.sessions.Create(ctx, userID, r.UserAgent(), clientIP(r), auth.RefreshTokenTTL)
	if err != nil {
		return err
	}
	access, err := h.validator.IssueAccessToken(userID, sess.ID, fullName, email)
	if err != nil {
		return err
	}
	refresh, err := h.validator.IssueRefreshToken(userID, sess.ID)
	if err != nil {
		return err
	}

	setAuthCookies(w, r, access, refresh)
	return nil
}

// errSessionsStoreUnconfigured signals that an auth path was reached
// without the sessions store wired in. Production main() always wires
// it; only test fixtures that go around NewRouter can hit this.
var errSessionsStoreUnconfigured = stringError("sessions store not configured")

type stringError string

func (e stringError) Error() string { return string(e) }

type signupRequest struct {
	FullName        string `json:"full_name"`
	Email           string `json:"email"`
	Password        string `json:"password"`
	InvitationToken string `json:"invitation_token,omitempty"`
}

var emailRegex = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)

// emailSlugCleanRE replaces characters that aren't valid in workspace slugs
// with hyphens. Hoisted to package level so Signup / Bootstrap don't
// recompile the regex on every call.
var emailSlugCleanRE = regexp.MustCompile(`[^a-z0-9-]`)

// Signup registers a new user. A user with live invitations joins those
// workspaces; one with none gets a default workspace of their own.
// POST /api/v1/auth/signup — disabled when CREWSHIP_ALLOW_SIGNUP is false.
//
// The response is deliberately the same 202 + body for a brand-new
// address and for one that already has an account: the pre-2026-07
// 409 "Email already registered" turned this endpoint into an email
// enumeration oracle for anyone who could reach it. Login (dummy-
// bcrypt timing equalizer) and /auth/forgot (always 200) were already
// de-enumerated; signup was the last one left.
//
// Consequences of that contract, all intentional:
//
//   - No session cookie. Signup used to log the new user straight in,
//     but Set-Cookie is part of the response — emitting it only on the
//     created path leaks existence exactly as loudly as the 409 did.
//     The dashboard now routes to /login?signup=submitted instead.
//   - No account id in the body, for the same reason. Placing a user
//     you only know the address of goes through a workspace invitation,
//     which this handler redeems — see redeemPendingInvitations.
//   - The collision is handled out-of-band the way recovery does it:
//     an "account already exists" notice to the address itself when a
//     mailer is configured, an info log with a hashed address when not.
//     It is dispatched AFTER the response is written, detached: the
//     send happens on the collision branch only, so awaiting it would
//     answer in latency exactly what the body refuses to.
//   - Both paths burn one bcrypt at cost 12, so the dominant cost is
//     the same on each. This is NOT a constant-time guarantee — the
//     created path still runs a write transaction. What is equalised
//     is the body, status, cookies, and the two big request-path costs.
//
// Residual, documented in docs/security/threat-model.mdx: with open
// signup and no email-verification step, an attacker who signs up with
// victim@example.com can still infer the answer by trying to log in
// with the password they just chose. Closing that needs verification-
// before-activation, which is tracked separately; this change removes
// the single-request oracle.
func (h *AuthHandler) Signup(w http.ResponseWriter, r *http.Request) {
	if !h.allowSignup {
		replyError(w, http.StatusForbidden, "Registration is disabled. Set CREWSHIP_ALLOW_SIGNUP=true to enable.")
		return
	}

	var req signupRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	req.Email = canonicalEmail(req.Email)

	if len(req.FullName) < 2 {
		replyError(w, http.StatusBadRequest, "Name must be at least 2 characters")
		return
	}
	if !emailRegex.MatchString(req.Email) {
		replyError(w, http.StatusBadRequest, "Invalid email address")
		return
	}
	if len(req.Password) < 8 {
		replyError(w, http.StatusBadRequest, "Password must be at least 8 characters")
		return
	}

	// Only bootstrap may create the first user, even on an installation
	// that permits public signup after setup.
	var initialized bool
	if err := h.db.QueryRowContext(r.Context(), "SELECT EXISTS (SELECT 1 FROM users)").Scan(&initialized); err != nil {
		replyInternalError(w, h.logger, "check whether setup is complete", err)
		return
	}
	if !initialized {
		replyError(w, http.StatusForbidden, "Complete first-admin setup before registering users")
		return
	}

	// Taken means any account answers to the address, or several older
	// accounts share it in different case (emailidentity.Ambiguous).
	_, found, ambiguous, err := lookupUserIDByEmail(r.Context(), h.db, req.Email)
	if err != nil {
		replyInternalError(w, h.logger, "check existing email", err)
		return
	}
	if found || ambiguous {
		// Address is taken. Spend one bcrypt so this path costs what
		// the create path costs (GenerateFromPassword at the same
		// bcryptCost below), then answer exactly as if we had created
		// the account. The owner hears about the attempt by email.
		_ = bcryptCompareHashAndPassword(dummyBcryptHash(), req.Password)
		// Answer FIRST. The notice is an outbound HTTPS call to a third
		// party and it happens on this branch only — awaited here it
		// would make the taken-address response measurably slower than
		// the created one on every instance with a mailer configured,
		// which is the same oracle in the time domain.
		writeSignupResponse(w)
		h.notifyExistingAccount(r.Context(), req.Email)
		return
	}

	hashed, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcryptCost)
	if err != nil {
		replyInternalError(w, h.logger, "hash password", err)
		return
	}

	slugBase := strings.Split(req.Email, "@")[0]
	slugBase = emailSlugCleanRE.ReplaceAllString(strings.ToLower(slugBase), "-")

	now := time.Now().UTC().Format(time.RFC3339)
	userID := generateCUID()
	workspaceID := generateCUID()
	memberID := generateCUID()

	ctx, publishAudit := withInvitationAudit(r.Context(), h.invitationJournal)
	r = r.WithContext(ctx)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin tx", err)
		return
	}
	defer tx.Rollback()

	inserted, err := tx.ExecContext(r.Context(),
		`INSERT INTO users (id, full_name, email, hashed_password, created_at, updated_at)
		 SELECT ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM users)`,
		userID, req.FullName, req.Email, string(hashed), now, now)
	if err != nil {
		// users.email is UNIQUE, so a concurrent signup for the same
		// address can land between our probe above and this INSERT.
		// That failure is existence-dependent — surfacing it as a 500
		// would put the oracle back, this time in the status code.
		if isDuplicateEmailErr(err) {
			h.logger.Info("signup: lost the insert race for an existing address",
				"email_hash", emailHashShort(req.Email))
			writeSignupResponse(w)
			return
		}
		replyInternalError(w, h.logger, "insert user", err)
		return
	}

	if n, err := inserted.RowsAffected(); err != nil {
		replyInternalError(w, h.logger, "signup: check user creation", err)
		return
	} else if n == 0 {
		replyError(w, http.StatusForbidden, "Complete first-admin setup before registering users")
		return
	}

	// Invitations first: a person who signs up because they were invited
	// joins those workspaces and gets no empty workspace of their own
	// (#3006). Only a signup with nothing to redeem gets one to work in.
	joined, err := redeemPendingInvitations(r.Context(), tx, userID, req.Email, req.InvitationToken, now, h.checkInvitationAdmission)
	if errors.Is(err, errInvitationConflict) || errors.Is(err, errGuestAdministrator) {
		writeJSON(w, http.StatusConflict, invitationConflict(err))
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "redeem invitations", err)
		return
	}

	slug := ""
	var notifyOwner func()
	if joined == 0 {
		slug = slugBase + "-" + workspaceID[:8]
		// kind = personal: this one person's own space, kept apart from the
		// workspaces people share in Admin › People & workspaces.
		_, err = tx.ExecContext(r.Context(),
			"INSERT INTO workspaces (id, name, slug, kind, created_at, updated_at) VALUES (?, ?, ?, 'personal', ?, ?)",
			workspaceID, req.FullName+"'s Workspace", slug, now, now)
		if err != nil {
			replyInternalError(w, h.logger, "insert workspace", err)
			return
		}
		// The new workspace's own copy of the Keeper defaults (a template).
		if err := governance.SeedWorkspace(r.Context(), tx, workspaceID); err != nil {
			replyInternalError(w, h.logger, "keeper template", err)
			return
		}
		if err := retention.ApplyDefaults(r.Context(), tx, workspaceID); err != nil {
			replyInternalError(w, h.logger, "retention defaults", err)
			return
		}
		memberResult, err := tx.ExecContext(r.Context(),
			"INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at) VALUES (?, ?, ?, ?, ?)",
			memberID, workspaceID, userID, "OWNER", now)
		if err != nil {
			replyInternalError(w, h.logger, "insert membership", err)
			return
		}
		notifyOwner, err = appendWorkspaceOwnerAudit(r.Context(), tx, h.invitationJournal, memberResult, workspaceID, memberID, userID, "signup_personal")
		if err != nil {
			replyInternalError(w, h.logger, "audit initial workspace owner", err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit tx", err)
		return
	}

	publishAudit()
	if notifyOwner != nil {
		notifyOwner()
	}
	h.logger.Info("signup: account created", "user_id", userID, "workspace", slug, "invitations_redeemed", joined)
	writeSignupResponse(w)
}

// redeemPendingInvitations binds redemption to the presented invitation secret
// and the account's email. It runs inside the caller's transaction so membership
// and token consumption commit together. Existing-account signup never calls it.
func redeemPendingInvitations(ctx context.Context, tx *sql.Tx, userID, email, token, now string, admission ...func(context.Context, *sql.Tx, string) error) (int, error) {
	if !validInvitationProof(token) {
		return 0, nil
	}
	return redeemInvitations(ctx, tx, userID, email, invitationTokenHash(token), token, now, admission...)
}

// redeemInvitations accepts the invitation stored under proof. legacy is the
// same proof as very old rows store it, in the clear.
func redeemInvitations(ctx context.Context, tx *sql.Tx, userID, email, proof, legacy, now string, admission ...func(context.Context, *sql.Tx, string) error) (int, error) {
	// Compare parsed instants: RFC3339 TEXT and SQLite datetime TEXT sort
	// differently within one date. julianday also handles offsets/fractions.
	rows, err := tx.QueryContext(ctx, `
		SELECT i.id, i.workspace_id, i.role,i.token,i.access_mode,i.rights_json,i.invited_by FROM workspace_invitations i
		JOIN workspaces w ON w.id = i.workspace_id AND w.deleted_at IS NULL
		WHERE LOWER(i.email) = LOWER(?) AND i.token NOT LIKE 'revoked:%' AND (i.token=? OR (i.token NOT LIKE 'sha256:%' AND i.token=?)) AND i.accepted_at IS NULL
		  AND julianday(i.expires_at) > julianday('now')
 AND i.role IN ('ADMIN','MANAGER','MEMBER','VIEWER')
 AND EXISTS(SELECT 1 FROM users inviter JOIN workspace_members grantor ON grantor.user_id=inviter.id AND grantor.workspace_id=i.workspace_id
 WHERE inviter.id=i.invited_by AND inviter.suspended_at IS NULL
 AND grantor.role IN ('OWNER','ADMIN') AND (i.role!='ADMIN' OR grantor.role='OWNER')
 AND NOT EXISTS(SELECT 1 FROM workspace_members restricted_member WHERE restricted_member.user_id=inviter.id AND restricted_member.access_mode='restricted'))`, email, proof, legacy)
	if err != nil {
		return 0, err
	}
	type invite struct{ id, workspaceID, role, storedToken, mode, rights, issuer string }
	var pending []invite
	for rows.Next() {
		var inv invite
		if err := rows.Scan(&inv.id, &inv.workspaceID, &inv.role, &inv.storedToken, &inv.mode, &inv.rights, &inv.issuer); err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, inv)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(pending) == 0 {
		var stale bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_invitations WHERE LOWER(email)=LOWER(?) AND token NOT LIKE 'revoked:%' AND (token=? OR (token NOT LIKE 'sha256:%' AND token=?)) AND accepted_at IS NULL AND access_mode='restricted')`, email, proof, legacy).Scan(&stale); err != nil {
			return 0, err
		}
		if stale {
			return 0, errInvitationConflict
		}
	}
	for _, inv := range pending {
		if err := administratorAccountEligible(ctx, tx, userID, inv.role); err != nil {
			return 0, err
		}
		if inv.mode == "restricted" {
			if err := guestAccountEligible(ctx, tx, userID); err != nil {
				return 0, err
			}
		}
		var existingRole string
		err := tx.QueryRowContext(ctx, `SELECT role FROM workspace_members WHERE workspace_id=? AND user_id=?`, inv.workspaceID, userID).Scan(&existingRole)
		if err != nil && err != sql.ErrNoRows {
			return 0, err
		}
		if err == nil && (existingRole != inv.role || inv.mode == "restricted") {
			return 0, errInvitationConflict
		}
		if err == sql.ErrNoRows {
			for _, check := range admission {
				if check != nil {
					if err := check(ctx, tx, inv.workspaceID); err != nil {
						return 0, err
					}
				}
			}
		}
		claim, err := tx.ExecContext(ctx, `UPDATE workspace_invitations SET accepted_at=? WHERE id=? AND token=? AND token NOT LIKE 'revoked:%' AND accepted_at IS NULL AND julianday(expires_at)>julianday('now')`, now, inv.id, inv.storedToken)
		if err != nil {
			return 0, err
		}
		n, err := claim.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n != 1 {
			return 0, errInvitationConflict
		}
		if existingRole == "" {
			memberID := generateCUID()
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES(?,?,?,?,?)`, memberID, inv.workspaceID, userID, inv.role, now); err != nil {
				return 0, err
			}
			if err := leaveGroupChatsTx(ctx, tx, inv.workspaceID, userID); err != nil {
				return 0, err
			}
		}
		if inv.mode == "restricted" {
			var rights []access.Right
			if json.Unmarshal([]byte(inv.rights), &rights) != nil || rights == nil {
				return 0, errInvitationConflict
			}
			var membershipID string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM workspace_members WHERE user_id=? AND workspace_id=?`, userID, inv.workspaceID).Scan(&membershipID); err != nil {
				return 0, err
			}
			if _, err := (access.Store{}).ReplaceIn(ctx, tx, inv.issuer, userID, inv.workspaceID, "restricted", access.Membership{ID: membershipID, Revision: 1}, rights); err != nil {
				if errors.Is(err, access.ErrDenied) || errors.Is(err, access.ErrConflict) {
					return 0, errInvitationConflict
				}
				return 0, err
			}
		}

		if err := appendInvitationAudit(ctx, tx, journal.EntryInvitationAccepted, inv.workspaceID, userID, inv.id, inv.role, userID); err != nil {
			return 0, err
		}

	}

	return len(pending), nil
}

// writeSignupResponse writes the no-enumeration signup response. Single
// helper — like the recovery handler's writeForgotResponse — so every
// path answers with byte-identical bytes and nobody can reintroduce a
// distinguishing branch by accident.
func writeSignupResponse(w http.ResponseWriter) {
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":      true,
		"message": "If that email address isn't already registered, the account has been created. Sign in at /login to continue.",
	})
}

// isDuplicateEmailErr reports whether err is the UNIQUE violation on
// users.email. Matched on the driver's message because modernc/sqlite
// surfaces constraint failures as an opaque error type whose code we'd
// have to import the driver to inspect — and the api package
// deliberately stays driver-agnostic.
func isDuplicateEmailErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") &&
		(strings.Contains(msg, "users.email") || strings.Contains(msg, "idx_users_email_nocase"))
}

// notifyExistingAccount is the out-of-band half of the de-enumerated
// signup: the HTTP response can't say "you already have an account",
// so we tell the address itself. Mirrors /auth/forgot — when no mailer
// is configured (the common self-hosted case) we only log, with the
// address hashed so the log isn't its own enumeration surface.
//
// The send runs in a detached goroutine and the caller must already
// have written the response. Both halves of that matter: the send only
// happens on the collision branch, so any time it spends is a direct
// read on "does this address exist" for anyone with a stopwatch. The
// context is derived with WithoutCancel because r.Context() is dead the
// moment the handler returns; the explicit timeout is what bounds it.
//
// Errors are swallowed on purpose: the response has already gone out,
// and a send failure must not change it.
func (h *AuthHandler) notifyExistingAccount(ctx context.Context, email string) {
	if h.mail == nil || !h.mail.Configured() {
		h.logger.Info("signup: attempt on an address that already has an account (no mailer configured, owner not notified)",
			"email_hash", emailHashShort(email))
		return
	}
	sendCtx := context.WithoutCancel(ctx)
	// Registered with both: mailWG is the caller-facing handle
	// (WaitForPendingMail), beginBackgroundWork is the package-wide
	// drain that covers tests which never learn this handler has a
	// waiter of its own. See background.go.
	h.mailWG.Add(1)
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		defer h.mailWG.Done()
		sendCtx, cancel := context.WithTimeout(sendCtx, 30*time.Second)
		defer cancel()
		if err := h.mail.Send(sendCtx, mailer.Message{
			To:      email,
			Subject: "Someone tried to sign up with your Crewship email",
			HTML:    existingAccountEmailHTML(),
			Text:    existingAccountEmailText(),
		}); err != nil {
			h.logger.Error("signup: notify existing account failed", "error", err, "email_hash", emailHashShort(email))
		}
	}()
}

// WaitForPendingMail blocks until every detached collision notice has
// finished. Only tests and shutdown need it; request handlers must
// never call it (that would put the mailer back on the request path).
func (h *AuthHandler) WaitForPendingMail() { h.mailWG.Wait() }

func existingAccountEmailHTML() string {
	return `<!doctype html>
<html><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;max-width:560px;margin:0 auto;padding:32px;color:#18181b;">
<h2 style="margin:0 0 16px 0;font-size:20px;">You already have a Crewship account</h2>
<p>Someone (hopefully you) just tried to create a Crewship account with this email address. One already exists, so nothing was changed.</p>
<p>If that was you, sign in with your existing password — or use the "Forgot password" link if you don't remember it.</p>
<p style="color:#71717a;font-size:13px;">If it wasn't you, no action is needed: your password was not changed and no new account was created.</p>
</body></html>`
}

func existingAccountEmailText() string {
	return `Someone (hopefully you) just tried to create a Crewship account with this email address.

One already exists, so nothing was changed.

If that was you, sign in with your existing password — or use the "Forgot password" link if you don't remember it.

If it wasn't you, no action is needed: your password was not changed and no new account was created.`
}

// Bootstrap creates the first admin on an empty database. A code is
// required for both browser and CLI requests. The guarded insert remains
// authoritative when two operators submit the same code concurrently.
// POST /api/v1/bootstrap
func (h *AuthHandler) Bootstrap(w http.ResponseWriter, r *http.Request) {
	var initialized bool
	if err := h.db.QueryRowContext(r.Context(), "SELECT EXISTS (SELECT 1 FROM users)").Scan(&initialized); err != nil {
		h.logger.Error("bootstrap: check installation", "error", err)
		replyError(w, http.StatusServiceUnavailable, "Cannot check first-admin setup status")
		return
	}
	if initialized {
		replyError(w, http.StatusGone, "Already initialized — please log in at /login instead")
		return
	}
	var req struct {
		signupRequest
		SetupToken string          `json:"setup_token"`
		SignIn     json.RawMessage `json:"sign_in"`
	}
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	browser, err := parseBrowserSignIn(req.SignIn)
	if err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	// Before the account exists: this answer asks for a reload and another try.
	if refuseOutdatedSignInPage(w, r, browser) {
		return
	}
	if !h.authorizeBootstrap(w, req.SetupToken) {
		return
	}
	req.Email = canonicalEmail(req.Email)
	if len(req.FullName) < 2 {
		replyError(w, http.StatusBadRequest, "Name must be at least 2 characters")
		return
	}
	if !emailRegex.MatchString(req.Email) {
		replyError(w, http.StatusBadRequest, "Invalid email address")
		return
	}
	if len(req.Password) < 8 {
		replyError(w, http.StatusBadRequest, "Password must be at least 8 characters")
		return
	}

	hashed, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcryptCost)
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: hash password", err)
		return
	}

	slugBase := strings.Split(req.Email, "@")[0]
	slugBase = emailSlugCleanRE.ReplaceAllString(strings.ToLower(slugBase), "-")

	now := time.Now().UTC().Format(time.RFC3339)
	userID := generateCUID()
	workspaceID := generateCUID()
	memberID := generateCUID()

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: begin tx", err)
		return
	}
	defer tx.Rollback()

	// The code may have expired while hashing or waiting for the writer.
	if !h.authorizeBootstrap(w, req.SetupToken) {
		return
	}

	// onboarding_completed=0 on purpose: the new /bootstrap → /onboarding
	// flow runs the workspace + crew template + adapter wizard AFTER
	// the admin row exists. Pre-2026-05-13 the bootstrap handler WAS
	// the entire onboarding (it created a default workspace and that
	// was it), so this column was set to 1 unconditionally. With the
	// split-screen onboarding wizard now responsible for picking the
	// crew template and adapter, the flag must stay 0 until /onboarding/setup
	// fires — otherwise the dashboard gate sees "done" and skips
	// straight past the wizard the user just sent themselves into.
	//
	// Only one transaction can create the first user, even if the
	// requests use different email addresses.
	res, err := tx.ExecContext(r.Context(),
		`INSERT INTO users (id, full_name, email, hashed_password, onboarding_completed, created_at, updated_at)
		 SELECT ?, ?, ?, ?, 0, ?, ?
		 WHERE NOT EXISTS (SELECT 1 FROM users)`,
		userID, req.FullName, req.Email, string(hashed), now, now)
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: insert user", err)
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: rows affected", err)
		return
	}
	if n == 0 {
		// A concurrent caller won the race between our pre-tx COUNT
		// and this INSERT. Their row is the authoritative admin;
		// ours would be a duplicate that the singleton guard
		// silently dropped.
		replyError(w, http.StatusGone, "Already initialized — please log in at /login instead")
		return
	}

	slug := slugBase + "-" + workspaceID[:8]
	_, err = tx.ExecContext(r.Context(),
		"INSERT INTO workspaces (id, name, slug, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		workspaceID, req.FullName+"'s Workspace", slug, now, now)
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: insert workspace", err)
		return
	}
	if err := governance.SeedWorkspace(r.Context(), tx, workspaceID); err != nil {
		replyInternalError(w, h.logger, "bootstrap: keeper template", err)
		return
	}

	memberResult, err := tx.ExecContext(r.Context(),
		"INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at) VALUES (?, ?, ?, ?, ?)",
		memberID, workspaceID, userID, "OWNER", now)
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: insert membership", err)
		return
	}

	// Generate CLI token for immediate CLI access. 32 bytes = 256-bit
	// entropy, matching CLITokenHandler.Create (Patch J). Pre-M6 this
	// path minted 20-byte (160-bit) tokens — a live-test inconsistency
	// caught by the A/B run against dev1 8084. Bootstrap is a single
	// one-shot operation and the issued token is the FIRST admin
	// credential on a new install, so entropy parity with the rest of
	// the token surface is the right default.
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		replyInternalError(w, h.logger, "bootstrap: generate token", err)
		return
	}
	cliToken := cliTokenPrefix + hex.EncodeToString(tokenBytes)
	tokenHash := sha256.Sum256([]byte(cliToken))
	tokenHashHex := hex.EncodeToString(tokenHash[:])
	tokenID := generateCUID()

	// Bootstrap tokens explicitly tier='STANDARD' — the bootstrap
	// admin lands as workspace OWNER and can mint themselves an
	// ADMIN-tier token afterward via /api/v1/auth/cli-token. We
	// don't auto-issue an admin token here because the bootstrap
	// flow is unauthenticated up to this point; the user hasn't
	// agreed to any 7-day expiry contract yet.
	tokenResult, err := tx.ExecContext(r.Context(),
		"INSERT INTO cli_tokens (id, user_id, name, token_hash, tier, created_at) VALUES (?, ?, ?, ?, 'STANDARD', ?)",
		tokenID, userID, "bootstrap", tokenHashHex, now)
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: insert cli_token", err)
		return
	}

	if err := auditCLITokenTx(r.Context(), tx, userID, tokenID, "auth.cli_token_created"); err != nil {
		replyInternalError(w, h.logger, "bootstrap: token audit", err)
		return
	}
	notifyOwner, err := appendWorkspaceOwnerAudit(r.Context(), tx, h.invitationJournal, memberResult, workspaceID, memberID, userID, "bootstrap")
	if err != nil {
		replyInternalError(w, h.logger, "bootstrap: audit initial workspace owner", err)
		return
	}
	if err := ackCLITokenMutationTx(r.Context(), tx, tokenResult, tokenID, userID, nil); err != nil {
		replyInternalError(w, h.logger, "bootstrap: acknowledge token", err)
		return
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "bootstrap: commit", err)
		return
	}

	// Consume only after all writes commit. A rolled-back attempt can retry.
	h.closeBootstrapWindow()
	if notifyOwner != nil {
		notifyOwner()
	}

	// Set browser session cookies inline so the freshly-created admin
	// lands authenticated on /onboarding without the frontend having
	// to chain a /api/auth/callback/credentials call (which was racing
	// against the auth-tier rate limiter and getting 403'd, dropping
	// the user back on /login?registered=true).
	//
	// Same pattern Signup uses: background-derived context decoupled
	// from r.Context() so a client disconnect between tx.Commit and
	// sessions.Create doesn't roll back the user we just created.
	authCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.setSessionCookies(authCtx, w, r, userID, req.FullName, req.Email, browser); err != nil {
		h.logger.Error("bootstrap: set session cookies", "error", err)
		// Don't roll back the admin row — bootstrap can't be retried
		// once a user exists, and the user can always log in manually
		// with the password they just typed. Surface the partial
		// success so the frontend can route to /login?registered=true.
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"user_id":         userID,
			"email":           req.Email,
			"workspace_id":    workspaceID,
			"cli_token":       cliToken,
			"session_pending": true,
		})
		return
	}

	h.logger.Info("bootstrap: admin created", "email", req.Email, "workspace", slug)

	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"user_id":      userID,
		"email":        req.Email,
		"workspace_id": workspaceID,
		"cli_token":    cliToken,
	})
}

// WsToken generates a short-lived JWE for authenticating WebSocket connections.
// GET /api/v1/ws-token — works with session cookies and unrestricted CLI tokens.
// Limited CLI tokens cannot mint a ticket until scope-bearing chat authority is
// supported; issuing an identity-only ticket would discard their restrictions.
//
// For browser auth: ticket carries user.SessionID so the WS hub can
// enforce server-side revocation (close 4401 if the session gets
// revoked while the WS is up).
//
// CLI tickets carry the original CLI-token row ID and its expiry. Both kinds
// are revalidated on upgrade and revoked through the shared stream registry.
func (h *AuthHandler) WsToken(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		writeAuthError(w, http.StatusUnauthorized, reasonNoCredentials)
		return
	}
	if limitedChatToken(r.Context()) {
		replyError(w, http.StatusForbidden, "scoped_token_chat_unavailable")
		return
	}
	// Audit H7: defensive nil check. The router only mounts AuthHandler
	// when JWTSecret is configured (so validator is non-nil at startup),
	// but a misconfigured deployment that wires the handler without a
	// validator would panic on the next line. Fail closed instead.
	if h.validator == nil {
		h.logger.Error("WsToken called without configured JWT validator")
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	var jweToken string
	var err error
	if user.OriginalCredential != nil {
		jweToken, err = h.validator.IssueOriginalCredentialWSTicket(user.ID, user.SessionID, user.TokenID, user.Name, user.Email, *user.OriginalCredential)
	} else {
		// Existing legacy callers remain supported, without original provenance
		// and therefore without eligibility for new Mooring admission.
		jweToken, err = h.validator.IssueCredentialWSTicket(user.ID, user.SessionID, user.TokenID, user.Name, user.Email, user.CredentialExpiresAt)
	}
	if err != nil {
		replyInternalError(w, h.logger, "issue ws ticket", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	response := map[string]string{"token": jweToken}
	if original := user.OriginalCredential; original != nil && original.Kind == AuthKindSession {
		response["credential_expires_at"] = original.ExpiresAt
		response["credential_binding"] = original.Binding
	}
	writeJSON(w, http.StatusOK, response)
}
