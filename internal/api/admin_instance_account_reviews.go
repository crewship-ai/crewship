package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

// accountReview is an account whose first sign-in link may have reached
// somebody other than its person. See migrate_setup_link_accounts.go.
type accountReview struct {
	UserID   string `json:"user_id"`
	Email    string `json:"email"`
	FullName string `json:"full_name"`
	// Result is what the upgrade did: "suspended" or only "listed".
	Result string `json:"result"`
	// Evidence is "workspace_link", "administrator_link" or "unrecorded".
	Evidence              string   `json:"evidence"`
	InstanceAdministrator bool     `json:"instance_administrator"`
	Workspaces            []string `json:"workspaces"`
	// OtherwiseSuspended means that somebody suspended the account too, before
	// the upgrade or after it. Settling the review leaves that as it is.
	OtherwiseSuspended bool   `json:"otherwise_suspended"`
	SuspendedReason    string `json:"suspended_reason"` // theirs, may be empty
}

const openAccountReview = `SELECT result FROM account_access_reviews WHERE user_id=? AND resolved_at IS NULL`

// openAccountReviewTx returns "" when nothing is left to check.
func openAccountReviewTx(ctx context.Context, tx *sql.Tx, userID string) (string, error) {
	var result string
	err := tx.QueryRowContext(ctx, openAccountReview, userID).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return result, err
}

// ListAccountReviews returns the accounts nobody has checked since the upgrade.
// GET /api/v1/admin/instance/account-reviews
func (h *InstanceAdminHandler) ListAccountReviews(w http.ResponseWriter, r *http.Request) {
	rows, err := h.db.QueryContext(r.Context(), `SELECT u.id,u.email,COALESCE(u.full_name,''),r.result,r.evidence,COALESCE(u.instance_role,'')='ADMIN',COALESCE(w.name,''),
		`+database.OtherwiseSuspended+`,CASE WHEN `+database.OtherwiseSuspended+` THEN COALESCE(suspended_reason,'') ELSE '' END
		FROM account_access_reviews r JOIN users u ON u.id=r.user_id
		LEFT JOIN workspace_members m ON m.user_id=u.id LEFT JOIN workspaces w ON w.id=m.workspace_id AND w.deleted_at IS NULL
		WHERE r.resolved_at IS NULL ORDER BY r.result='suspended' DESC,u.email,u.id,w.name`)
	if err != nil {
		replyInternalError(w, h.logger, "list account reviews", err)
		return
	}
	defer rows.Close()
	out := []accountReview{}
	for rows.Next() {
		var a accountReview
		var workspace string
		if err := rows.Scan(&a.UserID, &a.Email, &a.FullName, &a.Result, &a.Evidence, &a.InstanceAdministrator, &workspace, &a.OtherwiseSuspended, &a.SuspendedReason); err != nil {
			replyInternalError(w, h.logger, "read account review", err)
			return
		}
		if n := len(out); n == 0 || out[n-1].UserID != a.UserID {
			a.Workspaces = []string{}
			out = append(out, a)
		}
		if last := &out[len(out)-1]; workspace != "" {
			last.Workspaces = append(last.Workspaces, workspace)
		}
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list account reviews", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// settleAccountReviewRequest repeats the address the administrator checked.
type settleAccountReviewRequest struct {
	Email string `json:"email"`
	// Decision is "renew" (replace the sign-in and lift the suspension) or
	// "keep" (a listed account is fine as it is).
	Decision string `json:"decision"`
}

type settleAccountReviewResponse struct {
	UserID    string `json:"user_id"`
	Email     string `json:"email"`
	SetupURL  string `json:"setup_url"` // empty for "keep", and while Suspended
	ExpiresAt string `json:"expires_at"`
	// Suspended says that somebody else's suspension stays. Lifting it, and a
	// setup link after that, are steps of their own.
	Suspended bool `json:"suspended"`
}

// SettleAccountReview records that an instance administrator checked one
// person. Renewing ends every way in that existed before, so whoever used the
// account until now is out, and returns a new setup link for the person. An
// account that somebody suspended otherwise stays suspended and gets no link.
// POST /api/v1/admin/instance/account-reviews/{userId}
func (h *InstanceAdminHandler) SettleAccountReview(w http.ResponseWriter, r *http.Request) {
	id, email, ok := h.person(w, r)
	if !ok {
		return
	}
	var req settleAccountReviewRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.Decision != "renew" && req.Decision != "keep" {
		replyError(w, http.StatusBadRequest, "decision must be renew or keep")
		return
	}
	if req.Email != email {
		replyError(w, http.StatusConflict, "This account has changed. Load the list again.")
		return
	}
	actor := UserFromContext(r.Context())
	if req.Decision == "renew" && actor.ID == id {
		replyError(w, http.StatusConflict, "You are signed in with this account. Change your password instead, or ask another instance administrator.")
		return
	}
	origin := setupLinkOrigin(r)
	if req.Decision == "renew" && origin == "" {
		replyError(w, http.StatusServiceUnavailable, "cannot determine this instance's URL; set CREWSHIP_PUBLIC_URL")
		return
	}
	ctx := r.Context()
	out := settleAccountReviewResponse{UserID: id, Email: email}
	refuse := func(message string) error {
		replyError(w, http.StatusConflict, message)
		return errNothingToDo
	}
	if !h.inTx(w, r, "settle account review", func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339)
		result, err := openAccountReviewTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if result == "" {
			return refuse("Somebody has already checked this account.")
		}
		if req.Decision == "keep" {
			if result == "suspended" {
				return refuse("This account is suspended. Renew its access after you check the person.")
			}
			if err := resolveAccountReviewTx(ctx, tx, id, actor.ID, "kept", now); err != nil {
				return err
			}
			return auditInstance(ctx, r, tx, "instance.account_review_kept", "user", id, "", nil)
		}
		var suspended bool
		if err := tx.QueryRowContext(ctx, `SELECT suspended_at IS NOT NULL,`+database.OtherwiseSuspended+` FROM users WHERE id=?`, id).Scan(&suspended, &out.Suspended); err != nil {
			return err
		}
		if suspended && result != "suspended" {
			return refuse("this account is suspended; reactivate it first")
		}
		for _, query := range []string{
			`UPDATE user_sessions SET revoked_at=?2, revoked_reason='` + reasonAdminRevoke + `' WHERE user_id=?1 AND revoked_at IS NULL`,
			`DELETE FROM accounts WHERE userId=?1 AND ?2<>''`,
			`UPDATE users SET hashed_password=NULL, email_verified=NULL,
				failed_login_count=0, locked_until=NULL, last_failed_login_at=NULL, updated_at=?2 WHERE id=?1`,
		} {
			if _, err := tx.ExecContext(ctx, query, id, now); err != nil {
				return err
			}
		}
		if !out.Suspended {
			if err := liftSuspensionTx(ctx, tx, id); err != nil {
				return err
			}
		}
		if err := MarkAccessRevokedTx(ctx, tx, id); err != nil {
			return err
		}
		if err := invalidateRecoveryTokensTx(ctx, tx, id); err != nil {
			return err
		}
		if _, err := RevokeRecoveryCLITokensTx(ctx, tx, actor.ID, id, now); err != nil {
			return err
		}
		if err := resolveAccountReviewTx(ctx, tx, id, actor.ID, "renewed", now); err != nil {
			return err
		}
		if !out.Suspended {
			raw, expires, err := issueSetupTokenTx(ctx, tx, email)
			if err != nil {
				return err
			}
			out.SetupURL, out.ExpiresAt = setupLinkURL(origin, raw), expires.Format(time.RFC3339)
		}
		return auditInstance(ctx, r, tx, "instance.account_access_renewed", "user", id, "", map[string]any{"was_suspended": suspended, "stays_suspended": out.Suspended})
	}) {
		return
	}
	if req.Decision == "renew" && h.streams != nil {
		h.streams.NotifyAccountRevoked(id)
	}
	writeJSON(w, http.StatusOK, out)
}

func resolveAccountReviewTx(ctx context.Context, tx *sql.Tx, userID, actor, how, now string) error {
	_, err := tx.ExecContext(ctx, `UPDATE account_access_reviews SET resolved_at=?, resolved_by=NULLIF(?,''), resolution=? WHERE user_id=? AND resolved_at IS NULL`, now, actor, how, userID)
	return err
}

func liftSuspensionTx(ctx context.Context, tx *sql.Tx, userID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE users SET suspended_at=NULL, suspended_reason=NULL WHERE id=?`, userID)
	return err
}

// RestoreLocalAccessTx lifts the suspension by the upgrade from an account
// whose password was just replaced on the server itself, and ends its other
// ways to sign in. A suspension that somebody decided goes only with
// reactivate. It also works on the database of an older version, which keeps
// no reviews.
func RestoreLocalAccessTx(ctx context.Context, tx *sql.Tx, userID, now string, reactivate bool) error {
	var otherwise bool
	if err := tx.QueryRowContext(ctx, `SELECT `+database.OtherwiseSuspended+` FROM users WHERE id=?`, userID).Scan(&otherwise); err != nil {
		return err
	}
	if !otherwise || reactivate {
		if err := liftSuspensionTx(ctx, tx, userID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE userId=?`, userID); err != nil {
		return err
	}
	var reviews bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='account_access_reviews')`).Scan(&reviews); err != nil || !reviews {
		return err
	}
	return resolveAccountReviewTx(ctx, tx, userID, "", "renewed", now)
}
