package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// AcceptInvitation is an explicit authenticated handoff. Narrow automation
// credentials cannot add membership authority to their owner.
func (h *AuthHandler) AcceptInvitation(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, 401, "Authentication required")
		return
	}
	if !canScope(r.Context(), "*") {
		replyError(w, 403, "An unrestricted session is required")
		return
	}
	var request struct {
		Token                     string `json:"token,omitempty"`
		InvitationID              string `json:"invitation_id,omitempty"`
		ConfirmAccountRestriction bool   `json:"confirm_account_restriction,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || (request.Token == "") == (request.InvitationID == "") || request.Token != "" && !validInvitationProof(request.Token) {
		replyError(w, 400, "Invitation token or invitation_id required")
		return
	}
	ctx, publishAudit := withInvitationAudit(r.Context(), h.invitationJournal)
	r = r.WithContext(ctx)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "accept invitation", err)
		return
	}
	defer tx.Rollback()
	// Use the live account identity, rather than the JWT's possibly stale email.
	var email string
	if tx.QueryRowContext(r.Context(), `SELECT email FROM users WHERE id=? AND suspended_at IS NULL`, user.ID).Scan(&email) != nil {
		replyError(w, 404, "Invitation unavailable")
		return
	}
	proof, legacy := invitationTokenHash(request.Token), request.Token
	if request.InvitationID != "" {
		if proof, err = openInvitationProof(ctx, tx, user.ID, request.InvitationID); errors.Is(err, sql.ErrNoRows) {
			replyError(w, 404, "Invitation unavailable")
			return
		} else if err != nil {
			replyInternalError(w, h.logger, "read own invitation", err)
			return
		}
		legacy = proof
	}
	if !request.ConfirmAccountRestriction {
		var guest bool
		err = tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM workspace_invitations i JOIN workspaces w ON w.id=i.workspace_id AND w.deleted_at IS NULL WHERE i.token NOT LIKE 'revoked:%' AND (i.token=? OR (i.token NOT LIKE 'sha256:%' AND i.token=?)) AND LOWER(i.email)=LOWER(?) AND i.access_mode='restricted' AND i.accepted_at IS NULL AND julianday(i.expires_at)>julianday('now'))`, proof, legacy, email).Scan(&guest)
		if err != nil {
			replyInternalError(w, h.logger, "check Guest invitation", err)
			return
		}
		if guest {
			writeJSON(w, 400, map[string]string{"error": "Accepting this Guest invitation restricts your entire account across workspaces.", "code": "guest_confirmation_required"})
			return
		}
	}
	_, err = redeemInvitations(r.Context(), tx, user.ID, email, proof, legacy, time.Now().UTC().Format(time.RFC3339), h.checkInvitationAdmission)
	if errors.Is(err, errInvitationConflict) || errors.Is(err, errGuestAdministrator) {
		writeJSON(w, http.StatusConflict, invitationConflict(err))
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "accept invitation", err)
		return
	}
	// Signup may have consumed this proof already. Resolve a retry only for
	// the matching live account while its membership still exists.
	var workspaceID string
	err = tx.QueryRowContext(ctx, `SELECT i.workspace_id
		FROM workspace_invitations i
		JOIN workspaces w ON w.id=i.workspace_id AND w.deleted_at IS NULL
		JOIN workspace_members m ON m.workspace_id=i.workspace_id AND m.user_id=?
		WHERE i.token NOT LIKE 'revoked:%' AND (i.token=? OR (i.token NOT LIKE 'sha256:%' AND i.token=?))
		AND LOWER(i.email)=LOWER(?) AND i.accepted_at IS NOT NULL
		AND julianday(i.expires_at)>julianday('now')`,
		user.ID, proof, legacy, email).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, 404, "Invitation unavailable")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "resolve accepted invitation", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "accept invitation", err)
		return
	}
	publishAudit()
	writeJSON(w, 200, map[string]any{"ok": true, "workspace_id": workspaceID})
}

// OpenInvitations lists the invitations the signed-in person may accept
// without a mailed code.
// GET /api/v1/auth/invitations
func (h *AuthHandler) OpenInvitations(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, 401, "Authentication required")
		return
	}
	out, err := openInvitations(r.Context(), h.db, user.ID)
	if err != nil {
		replyInternalError(w, h.logger, "list own invitations", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
