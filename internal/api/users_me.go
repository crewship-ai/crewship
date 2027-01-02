package api

// Self-service profile endpoints (#867.1). Every authenticated user can
// edit their own identity fields, change their own password, and upload
// their own avatar (users_avatar.go, #889) without needing any workspace
// role.

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/passwordstate"
	"golang.org/x/crypto/bcrypt"
)

// UserProfileHandler serves /api/v1/users/me — the caller's own account.
type UserProfileHandler struct {
	db       *sql.DB
	logger   *slog.Logger
	sessions sessions.Store
	streams  *auth.StreamCredentials
	// validator verifies login-device cookies for the current-password
	// check. Nil in handler-only tests: the check then treats every
	// browser as unknown.
	validator *auth.JWTValidator
	// avatarRoot is the storage base for uploaded avatars (the router's
	// storagePath). Empty when storage isn't configured — avatar upload/serve
	// then fail closed rather than writing to an unintended location. Set via
	// SetAvatarRoot, mirroring MissionHandler.SetStoragePath.
	avatarRoot string
}

// NewUserProfileHandler wires the profile handler. A nil store uses the
// handler database so password changes still revoke sibling sessions.
func NewUserProfileHandler(db *sql.DB, logger *slog.Logger, store sessions.Store) *UserProfileHandler {
	if store == nil {
		store = sessions.NewDBStore(db)
	}
	return &UserProfileHandler{db: db, logger: logger, sessions: store}
}

// SetAvatarRoot points avatar storage at the given base path (the router's
// storagePath). Avatars land under <root>/avatars/<userID>.
func (h *UserProfileHandler) SetAvatarRoot(root string) { h.avatarRoot = root }

type userProfileResponse struct {
	ID        string  `json:"id"`
	Email     string  `json:"email"`
	FullName  *string `json:"full_name"`
	AvatarURL *string `json:"avatar_url"`
}

type updateProfileRequest struct {
	FullName *string `json:"full_name"`
}

// UpdateProfile updates the caller's own mutable identity fields.
// PATCH /api/v1/users/me
//
// Currently only full_name is editable. Email changes require a
// re-verification flow and are intentionally out of scope — an `email`
// field in the body is ignored.
func (h *UserProfileHandler) UpdateProfile(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req updateProfileRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.FullName == nil {
		replyError(w, http.StatusBadRequest, "no fields to update")
		return
	}
	name := strings.TrimSpace(*req.FullName)
	if len(name) < 1 || len(name) > 100 {
		replyError(w, http.StatusBadRequest, "full_name must be 1-100 characters")
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := h.db.ExecContext(r.Context(),
		"UPDATE users SET full_name = ?, updated_at = ? WHERE id = ?", name, now, user.ID); err != nil {
		replyInternalError(w, h.logger, "update profile", err)
		return
	}

	h.writeProfile(w, r, user.ID)
}

func (h *UserProfileHandler) writeProfile(w http.ResponseWriter, r *http.Request, userID string) {
	var resp userProfileResponse
	err := h.db.QueryRowContext(r.Context(),
		"SELECT id, email, full_name, avatar_url FROM users WHERE id = ?", userID).
		Scan(&resp.ID, &resp.Email, &resp.FullName, &resp.AvatarURL)
	if err != nil {
		replyInternalError(w, h.logger, "load profile", err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
	// RevokeCLITokens also revokes every live CLI token of the user —
	// including the one making the request, when it is a CLI caller.
	// Opt-in: a password rotation must not silently break scripts.
	RevokeCLITokens bool `json:"revoke_cli_tokens"`
}

// ChangePassword rotates the caller's password.
// POST /api/v1/users/me/password
//
// Verifies the current password, stores a fresh bcrypt hash, then
// revokes every OTHER active session for the user (reason
// "password_change") — the caller's current session is preserved so they
// are not logged out of the tab they just used. CLI-token callers have no
// current browser session, so all browser sessions are revoked. With
// `revoke_cli_tokens: true` every live CLI token is revoked as well.
//
// The current-password check is a credential-verification oracle: it
// answers differently for a right and a wrong guess (#1513). Holding a
// stolen session already lets an attacker act as the user, but it does
// NOT hand them the password itself — and recovering that buys
// persistence past session revocation plus whatever the person reused it
// on. So the check runs through checkAndLockoutOnFail, the exact same
// per-account lockout that guards sign-in, rather than a bare bcrypt
// compare that costs an attacker nothing to repeat. The router puts the
// route on the strict per-IP auth bucket for the same reason
// (routeWithRateLimiting).
func (h *UserProfileHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req changePasswordRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if len(req.NewPassword) < 8 {
		replyError(w, http.StatusBadRequest, "new password must be at least 8 characters")
		return
	}
	// bcrypt silently truncates — and GenerateFromPassword errors —
	// past 72 bytes, so reject over-long input as a 400 rather than
	// letting it become a 500.
	if len(req.NewPassword) > 72 {
		replyError(w, http.StatusBadRequest, "new password must be at most 72 bytes")
		return
	}

	var (
		email  string
		hashed sql.NullString
	)
	err := h.db.QueryRowContext(r.Context(),
		"SELECT email, hashed_password FROM users WHERE id = ?", user.ID).Scan(&email, &hashed)
	if err == sql.ErrNoRows {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "load password hash", err)
		return
	}
	if !passwordstate.Usable(hashed.String) {
		// OAuth-only accounts have no password to verify against. Checked
		// BEFORE the lockout path, which reports a password-less account as
		// plain "invalid credentials" — correct for sign-in (it must not
		// enumerate), wrong here (the caller is already authenticated as
		// this account and needs to be told to use recovery).
		replyError(w, http.StatusBadRequest,
			"no password set for this account — use password recovery to set one")
		return
	}

	// Same verification path as sign-in: wrong guesses advance
	// users.failed_login_count and the per-source counter, lock this
	// source or throttle the account once they cross the threshold, and
	// a correct one clears them. Sharing the counter with login is
	// deliberate — an attacker who cannot afford failures on /api/auth
	// must not get a fresh, free budget of them here.
	checkedAt := time.Now()
	verifiedID, _, verr := checkAndLockoutOnFailFrom(r.Context(), h.db, email, req.CurrentPassword, checkedAt, signinOriginFor(r, h.validator, checkedAt))
	switch {
	case verr == nil && verifiedID == user.ID:
		// Current password confirmed.
	case errors.Is(verr, ErrAccountLocked):
		h.logger.Warn("password change blocked by account lockout", "user_id", user.ID)
		replyError(w, http.StatusLocked,
			"too many failed attempts — this account is temporarily locked")
		return
	case errors.Is(verr, ErrInvalidCredentials):
		replyError(w, http.StatusUnauthorized, "current password is incorrect")
		return
	case verr != nil:
		replyInternalError(w, h.logger, "verify current password", verr)
		return
	default:
		// No error, but the row the email resolved to is not the caller's.
		// Unreachable while emails are unique; refusing beats rotating the
		// password of whichever row won the lookup.
		h.logger.Error("password change: email resolved to a different user",
			"user_id", user.ID, "resolved_id", verifiedID)
		replyError(w, http.StatusUnauthorized, "current password is incorrect")
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcryptCost)
	if err != nil {
		replyInternalError(w, h.logger, "hash new password", err)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "password change: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	res, err := tx.ExecContext(r.Context(), `UPDATE users SET hashed_password=?,updated_at=? WHERE id=? AND hashed_password=?`, string(newHash), now, user.ID, hashed.String)
	if err != nil {
		replyInternalError(w, h.logger, "update password", err)
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		replyInternalError(w, h.logger, "acknowledge password", err)
		return
	}
	if n != 1 {
		replyError(w, http.StatusConflict, "password changed; retry with the current password")
		return
	}
	if err := acknowledgePasswordTx(r.Context(), tx, user.ID, string(newHash)); err != nil {
		replyInternalError(w, h.logger, "acknowledge password", err)
		return
	}
	// A reset or setup link issued before the change must not be able to
	// set the password again afterwards.
	if err := invalidateRecoveryTokensTx(r.Context(), tx, user.ID); err != nil {
		replyInternalError(w, h.logger, "invalidate recovery tokens", err)
		return
	}

	// Ends all work started before the change, also from this browser and with
	// CLI tokens that stay valid. Revoking sessions ends only their own.
	if _, err := tx.ExecContext(r.Context(), `UPDATE users SET authority_revision=authority_revision+1 WHERE id=?`, user.ID); err != nil {
		replyInternalError(w, h.logger, "end earlier work on password change", err)
		return
	}
	ids, notify, err := passwordSessionsTx(r.Context(), tx, h.sessions, user.ID, user.SessionID)
	if err != nil {
		replyInternalError(w, h.logger, "revoke sessions on password change", err)
		return
	}
	revoked := len(ids)
	tokensRevoked := int64(0)
	var tokenIDs []string
	if req.RevokeCLITokens {
		tokenIDs, err = revokeCLITokensAuditedTx(r.Context(), tx, user.ID, user.ID, now)
		if err != nil {
			replyPasswordAuditError(w, h.logger, "revoke cli tokens: audit", err)
			return
		}
		if err := ackCLITokenRevocationsTx(r.Context(), tx, tokenIDs, user.ID, now); err != nil {
			replyInternalError(w, h.logger, "revoke cli tokens: acknowledge", err)
			return
		}
		tokensRevoked = int64(len(tokenIDs))
	}
	if err := auditPasswordTx(r.Context(), tx, user.ID, "auth.password_changed", now, revoked, int(tokensRevoked)); err != nil {
		replyPasswordAuditError(w, h.logger, "audit password change", err)
		return
	}
	if err := acknowledgePasswordSessions(r.Context(), tx, user.ID, string(newHash), user.SessionID, ids); err != nil {
		replyInternalError(w, h.logger, "acknowledge password mutation", err)
		return
	}

	if err := ackCLITokenRevocationsTx(r.Context(), tx, tokenIDs, user.ID, now); err != nil {
		replyInternalError(w, h.logger, "final token revocation acknowledge", err)
		return
	}
	if req.RevokeCLITokens {
		var remaining bool
		if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM cli_tokens WHERE user_id = ? AND revoked_at IS NULL)`, user.ID).Scan(&remaining); err != nil {
			replyInternalError(w, h.logger, "check final token set", err)
			return
		}
		if remaining {
			replyInternalError(w, h.logger, "acknowledge final token set", errors.New("unrevoked CLI token remains"))
			return
		}
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit password change", err)
		return
	}
	if notify != nil {
		notify()
	}
	if req.RevokeCLITokens && tokensRevoked > 0 && h.streams != nil {
		h.streams.NotifyTokensRevoked(user.ID)
	}
	// The new password retired every device cookie of the account; this
	// browser just proved the old one, so it gets a cookie for the new.
	if h.validator != nil {
		if err := setLoginDeviceCookie(w, r, h.validator, user.ID, string(newHash), time.Now()); err != nil {
			h.logger.Warn("login device cookie not issued", "user_id", user.ID, "error", err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":            true,
		"sessions_revoked":   revoked,
		"cli_tokens_revoked": tokensRevoked,
	})
}
