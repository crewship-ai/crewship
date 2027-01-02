package api

import (
	"database/sql"

	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// pendingInvitation is an invitation as an instance administrator sees it:
// who asks for whom, and what is known about the account behind the address.
type pendingInvitation struct {
	ID            string `json:"id"`
	WorkspaceID   string `json:"workspace_id"`
	WorkspaceName string `json:"workspace_name"`
	Email         string `json:"email"`
	Role          string `json:"role"`
	RoleMeaning   string `json:"role_meaning"`
	Guest         bool   `json:"guest"`
	InvitedBy     string `json:"invited_by"`
	CreatedAt     string `json:"created_at"`
	ExpiresAt     string `json:"expires_at"`
	Approved      bool   `json:"approved"`
	// Account is "none", "not_set_up", "active" or "suspended".
	Account string `json:"account"`
}

// ListInvitations returns the open invitations of every workspace.
// GET /api/v1/admin/instance/invitations
func (h *InstanceAdminHandler) ListInvitations(w http.ResponseWriter, r *http.Request) {
	rows, err := h.db.QueryContext(r.Context(), `SELECT i.id, i.workspace_id, w.name, i.email, i.role, i.access_mode='restricted',
			COALESCE(b.email,''), i.created_at, i.expires_at, i.approved_at IS NOT NULL,
			CASE WHEN u.id IS NULL THEN 'none' WHEN u.suspended_at IS NOT NULL THEN 'suspended'
			     WHEN COALESCE(u.hashed_password,'') NOT IN ('','!') OR COALESCE(u.email_verified,'')!='' OR EXISTS(SELECT 1 FROM accounts a WHERE a.userId=u.id) THEN 'active'
			     ELSE 'not_set_up' END
		FROM workspace_invitations i JOIN workspaces w ON w.id=i.workspace_id AND w.deleted_at IS NULL
		LEFT JOIN users b ON b.id=i.invited_by
		LEFT JOIN users u ON u.id=(SELECT x.id FROM users x WHERE LOWER(x.email)=LOWER(i.email) ORDER BY x.email=i.email DESC LIMIT 1)
		WHERE i.accepted_at IS NULL AND i.token NOT LIKE 'revoked:%' AND julianday(i.expires_at)>julianday('now')
		ORDER BY i.created_at DESC, i.id`)
	if err != nil {
		replyInternalError(w, h.logger, "list open invitations", err)
		return
	}
	defer rows.Close()
	out := []pendingInvitation{}
	for rows.Next() {
		var p pendingInvitation
		if err := rows.Scan(&p.ID, &p.WorkspaceID, &p.WorkspaceName, &p.Email, &p.Role, &p.Guest, &p.InvitedBy, &p.CreatedAt, &p.ExpiresAt, &p.Approved, &p.Account); err != nil {
			replyInternalError(w, h.logger, "read open invitation", err)
			return
		}
		p.RoleMeaning = roleMeaning(p.Role)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list open invitations", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// approveInvitationRequest repeats what the administrator was shown, so an
// approval never lands on something else.
type approveInvitationRequest struct {
	WorkspaceID string `json:"workspace_id"`
	Email       string `json:"email"`
	Role        string `json:"role"`
}

type approveInvitationResponse struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	// SetupURL is set only for an account nobody has set up yet.
	SetupURL  string `json:"setup_url"`
	ExpiresAt string `json:"expires_at"`
}

// ApproveInvitation records that an instance administrator has checked the
// person behind an invitation. It creates the account if there is none and
// returns its setup link. The person joins only by accepting while signed in.
// POST /api/v1/admin/instance/invitations/{invitationId}/approve
func (h *InstanceAdminHandler) ApproveInvitation(w http.ResponseWriter, r *http.Request) {
	var req approveInvitationRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	origin := setupLinkOrigin(r)
	if origin == "" {
		replyError(w, http.StatusServiceUnavailable, "cannot determine this instance's URL; set CREWSHIP_PUBLIC_URL")
		return
	}
	ctx, id := r.Context(), r.PathValue("invitationId")
	out := approveInvitationResponse{ID: id}
	refuse := func(status int, message string) error {
		replyError(w, status, message)
		return errNothingToDo
	}
	if !h.inTx(w, r, "approve invitation", func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339)
		res, err := tx.ExecContext(ctx, `UPDATE workspace_invitations SET approved_at=?, approved_by=?
			WHERE id=? AND workspace_id=? AND email=? AND role=? AND accepted_at IS NULL AND token NOT LIKE 'revoked:%'
			AND julianday(expires_at)>julianday('now')
			AND EXISTS(SELECT 1 FROM workspaces w WHERE w.id=workspace_id AND w.deleted_at IS NULL)`,
			now, UserFromContext(ctx).ID, id, req.WorkspaceID, req.Email, req.Role)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return refuse(http.StatusConflict, "This invitation has changed or is no longer open. Load the list again.")
		}
		userID, found, ambiguous, err := lookupUserIDByEmail(ctx, tx, req.Email)
		if err != nil {
			return err
		}
		if ambiguous {
			return refuse(http.StatusConflict, "this email matches more than one existing account; resolve them first")
		}
		out.Email = canonicalEmail(req.Email)
		created := !found
		if created {
			if !strings.Contains(out.Email, "@") {
				return refuse(http.StatusBadRequest, "a valid email is required")
			}
			userID = uuid.NewString()
			if _, err := tx.ExecContext(ctx, `INSERT INTO users (id, email, created_at, updated_at) VALUES (?, ?, ?, ?)`, userID, out.Email, now, now); err != nil {
				return err
			}
		} else {
			var suspended bool
			if err := tx.QueryRowContext(ctx, `SELECT email, suspended_at IS NOT NULL FROM users WHERE id=?`, userID).Scan(&out.Email, &suspended); err != nil {
				return err
			}
			if suspended {
				return refuse(http.StatusConflict, "this account is suspended; reactivate it first")
			}
		}
		out.UserID = userID
		claimed, err := accountClaimedTx(ctx, tx, userID)
		if err != nil {
			return err
		}
		if !claimed {
			raw, expires, err := issueSetupTokenTx(ctx, tx, out.Email)
			if err != nil {
				return err
			}
			out.SetupURL, out.ExpiresAt = setupLinkURL(origin, raw), expires.Format(time.RFC3339)
		}
		return auditInstance(ctx, r, tx, "instance.invitation_approved", "user", userID, req.WorkspaceID, map[string]any{
			"invitation_id": id, "role": req.Role, "account_created": created, "setup_link_issued": !claimed,
		})
	}) {
		return
	}
	writeJSON(w, http.StatusOK, out)
}
