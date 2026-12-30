package api

// Workspace membership + invitation surfaces. Members live in
// workspace_members; invitations issue a token-gated link the
// recipient redeems via /api/v1/auth. Extracted from workspaces.go
// for readability.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/license"
)

type memberResponse struct {
	ID          string      `json:"id"`
	WorkspaceID string      `json:"workspace_id"`
	UserID      string      `json:"user_id"`
	Role        string      `json:"role"`
	CreatedAt   string      `json:"created_at"`
	UpdatedAt   string      `json:"updated_at"`
	User        *memberUser `json:"user,omitempty"`
	// AccessMode is "trusted" or "restricted". It is part of the member
	// access policy, which only a trusted OWNER/ADMIN may read
	// (GET /members/{id}/access), so it is omitted for every other caller.
	AccessMode string `json:"access_mode,omitempty"`
}

type memberUser struct {
	ID        string  `json:"id"`
	Email     string  `json:"email"`
	FullName  *string `json:"full_name"`
	AvatarURL *string `json:"avatar_url"`
}

// ListMembers returns all members of the workspace with their roles and user details.
// GET /api/v1/workspaces/{workspaceId}/members

func (h *WorkspaceHandler) ListMembers(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())

	seesAccess, err := callerReadsMemberAccess(r.Context(), h.db, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "list members access", err)
		return
	}

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT wm.id, wm.workspace_id, wm.user_id, wm.role, wm.created_at, wm.updated_at, wm.access_mode,
			u.id, u.email, u.full_name, u.avatar_url
		FROM workspace_members wm
		JOIN users u ON u.id = wm.user_id
		WHERE wm.workspace_id = ?
		ORDER BY wm.created_at ASC
	`, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "list members", err)
		return
	}
	defer rows.Close()

	var result []memberResponse
	for rows.Next() {
		var m memberResponse
		var u memberUser
		var mode string
		if err := rows.Scan(&m.ID, &m.WorkspaceID, &m.UserID, &m.Role, &m.CreatedAt, &m.UpdatedAt, &mode,
			&u.ID, &u.Email, &u.FullName, &u.AvatarURL); err != nil {
			replyInternalError(w, h.logger, "scan member", err)
			return
		}
		m.User = &u
		if seesAccess {
			m.AccessMode = mode
		}
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (members)", err)
		return
	}

	if result == nil {
		result = []memberResponse{}
	}

	writeJSON(w, http.StatusOK, result)
}

// callerReadsMemberAccess mirrors the member access policy read gate
// (access.Store.Policy): a workspace:admin token scope and a trusted
// OWNER/ADMIN membership in this workspace.
func callerReadsMemberAccess(ctx context.Context, q pageAuthQueryer, workspaceID string) (bool, error) {
	caller := UserFromContext(ctx)
	if caller == nil || workspaceID == "" || !canScope(ctx, "workspace:admin") {
		return false, nil
	}
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM workspace_members
		WHERE user_id = ? AND workspace_id = ? AND access_mode = 'trusted' AND role IN ('OWNER', 'ADMIN')`,
		caller.ID, workspaceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

type addMemberRequest struct {
	// UserID only. Deliberately NOT an email: resolving an arbitrary
	// address against the global users table would give every
	// OWNER/ADMIN — one signup away on an open instance — the account
	// existence oracle #1254 closed on the signup surface, and would let
	// them pull another tenant's users into their workspace by address
	// alone. Adding someone you only know the address of goes through
	// POST /workspaces/{id}/invitations, which the invitee redeems at
	// signup (see redeemPendingInvitations in auth.go).
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

// AddMember adds an existing account to the workspace with a specified role.
// Only for an instance administrator; everybody else invites by address.
// POST /api/v1/workspaces/{workspaceId}/members

func (h *WorkspaceHandler) AddMember(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	actor := UserFromContext(r.Context())
	if actor == nil {
		replyError(w, 401, "Authentication required")
		return
	}
	// An account joins a workspace after its person agrees, so everybody else
	// invites. Decided before the id is looked at: the answer is the same
	// whether an account has it or not.
	if admin, _, err := instanceAdminStatus(r.Context(), h.db, actor.ID); err != nil {
		replyInternalError(w, h.logger, "authorize member creation", err)
		return
	} else if !admin || !canScope(r.Context(), scopeInstanceAdmin) {
		replyError(w, http.StatusForbidden, "Only an instance administrator can add an account by its ID. Invite the person by email address instead.")
		return
	}

	if h.license != nil {
		if err := h.license.CheckMemberLimit(r.Context(), h.db, workspaceID); err != nil {
			if license.IsLimitError(err) {
				replyError(w, http.StatusPaymentRequired, err.Error())
				return
			}
			replyInternalError(w, h.logger, "check member limit", err)
			return
		}
	}

	var req addMemberRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	if req.UserID == "" {
		replyError(w, http.StatusBadRequest, "user_id is required")
		return
	}
	if req.Role == "" {
		req.Role = "MEMBER"
	}

	// V-02: Validate role against whitelist and prevent escalation
	validAssignableRoles := map[string]bool{"ADMIN": true, "MANAGER": true, "MEMBER": true, "VIEWER": true}
	if !validAssignableRoles[req.Role] {
		replyError(w, http.StatusBadRequest, "role must be ADMIN, MANAGER, MEMBER, or VIEWER")
		return
	}
	// Only OWNER can assign ADMIN role
	if req.Role == "ADMIN" && role != "OWNER" {
		replyError(w, http.StatusForbidden, "Only workspace owner can assign ADMIN role")
		return
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin member creation", err)
		return
	}
	defer tx.Rollback()
	if err := memberCreateActorIn(r.Context(), tx, actor.ID, workspaceID, req.Role); err != nil {
		if errors.Is(err, access.ErrDenied) {
			replyError(w, 403, "Forbidden")
		} else {
			replyInternalError(w, h.logger, "authorize member creation", err)
		}
		return
	}

	var existingID string
	err = tx.QueryRowContext(r.Context(),
		"SELECT id FROM workspace_members WHERE workspace_id = ? AND user_id = ?",
		workspaceID, req.UserID).Scan(&existingID)
	if err == nil {
		replyError(w, http.StatusConflict, "User is already a member of this workspace")
		return
	}
	if err != sql.ErrNoRows {
		replyInternalError(w, h.logger, "check existing member", err)
		return
	}

	var userExists bool
	err = tx.QueryRowContext(r.Context(), "SELECT 1 FROM users WHERE id = ?", req.UserID).Scan(&userExists)
	if err == sql.ErrNoRows {
		replyError(w, http.StatusNotFound, "User not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "check user exists", err)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	memberID := generateCUID()

	// First, because ending a place changes the revision of a membership.
	if err := leaveGroupChatsTx(r.Context(), tx, workspaceID, req.UserID); err != nil {
		replyInternalError(w, h.logger, "add member", err)
		return
	}
	result, err := tx.ExecContext(r.Context(),
		"INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
		memberID, workspaceID, req.UserID, req.Role, now, now)
	if err != nil {
		replyInternalError(w, h.logger, "insert member", err)
		return
	}

	if n, err := result.RowsAffected(); err != nil || n != 1 {
		replyInternalError(w, h.logger, "acknowledge member insert", errors.Join(err, errors.New("membership insert did not affect one row")))
		return
	}
	notify, err := h.appendMemberCreatedIn(r.Context(), tx, actor.ID, workspaceID, req.UserID, req.Role, now, access.Membership{ID: memberID, Mode: "trusted", Revision: 1})
	if err != nil {
		replyInternalError(w, h.logger, "audit member creation", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit member creation", err)
		return
	}
	if notify != nil {
		notify()
	}

	writeJSON(w, http.StatusCreated, memberResponse{
		ID:          memberID,
		WorkspaceID: workspaceID,
		UserID:      req.UserID,
		Role:        req.Role,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
}

// RemoveMember removes a user from the workspace (owners cannot remove themselves).
//
// docs/specs/pages.md §7.1 rule 1b: "When a user owner leaves the workspace,
// the page transfers to a crew, it is not deleted." Leaving a workspace
// happens here (an admin removing a member) and nowhere else in this
// package — there is no self-service "leave workspace" endpoint (verified:
// no other handler issues DELETE FROM workspace_members for a single row
// keyed on the caller's own user_id; workspaces_delete.go's bulk delete is
// whole-workspace teardown, which takes every page down with it, not a
// single member departing a workspace that keeps running). So this is the
// ONLY place pages_transfer_owner.go's transfer needs wiring outside the
// GDPR erasure cascade (admin_gdpr.go) that already calls it.
//
// Before the workspace_members row goes, every page the departing member
// owns in this workspace is transferred to a crew via
// transferDepartingUserPages — same resolution order, same refusal
// semantics, same journal entry + ADMIN/OWNER notice as the GDPR path. If
// no crew resolves for one or more pages, the WHOLE removal is refused
// (409) and the membership row survives untouched: a departed member must
// never keep owner authority over a page (isPageOwner, pages_authz.go)
// simply because nothing told the page it lost its owner.
//
// Because this is the only door out, it is also the only place that can
// unwind what workspace membership implied: the departure deletes the
// user's crew_members rows in this workspace alongside the
// workspace_members row, in one transaction (issue #1976). AddMember does
// not inspect crew_members, so anything left here would come back with the
// user if they are ever re-added — at whatever crew role they used to hold.
// DELETE /api/v1/workspaces/{workspaceId}/members/{memberId}

func (h *WorkspaceHandler) RemoveMember(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	memberID := r.PathValue("memberId")

	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	if memberID == "" {
		replyError(w, http.StatusBadRequest, "memberId is required")
		return
	}

	var memberRole, memberUserID string
	err := h.db.QueryRowContext(r.Context(),
		"SELECT role, user_id FROM workspace_members WHERE id = ? AND workspace_id = ?",
		memberID, workspaceID).Scan(&memberRole, &memberUserID)
	if err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "Member not found")
			return
		}
		replyInternalError(w, h.logger, "get member", err)
		return
	}

	if memberRole == "OWNER" {
		replyError(w, http.StatusForbidden, "Cannot remove workspace owner")
		return
	}

	actor := UserFromContext(r.Context())
	var actorID string
	if actor != nil {
		actorID = actor.ID
	}
	authorize := func(tx *sql.Tx) error {
		if _, err := invitationIssuerRole(r.Context(), tx, actorID, workspaceID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return access.ErrDenied
			}
			return err
		}
		var currentRole, currentUser string
		if err := tx.QueryRowContext(r.Context(), `SELECT role,user_id FROM workspace_members WHERE id=? AND workspace_id=?`, memberID, workspaceID).Scan(&currentRole, &currentUser); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return access.ErrDenied
			}
			return err
		}
		if currentRole == "OWNER" || currentUser != memberUserID {
			return access.ErrDenied
		}
		return nil
	}
	guestEnded, err := departWorkspaceAuthorized(r.Context(), h.db, h.journal, actorID, workspaceID, memberUserID, authorize)
	if err != nil {
		if errors.Is(err, access.ErrDenied) {
			replyError(w, http.StatusForbidden, "current workspace administrator and non-owner member required")
			return
		}
		var needsManual *ErrPagesNeedManualTransfer
		if errors.As(err, &needsManual) {
			// Middleware admission may be stale after waiting for the writer.
			// This workspace route has no instance-admin exception to Page access.
			ph := NewPageHandler(h.db, nil, h.logger)
			liveRole, roleErr := ph.liveContentHumanRole(r.Context(), workspaceID, actorID)
			if roleErr != nil || !canRole(liveRole, "manage") {
				replyError(w, http.StatusForbidden, "active trusted workspace administrator required")
				return
			}
			if liveRole != "OWNER" {
				var private bool
				if err := h.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM pages WHERE workspace_id=? AND owner_user_id=? AND private_audience=1)`, workspaceID, memberUserID).Scan(&private); err != nil {
					replyInternalError(w, h.logger, "authorize custody conflict", err)
					return
				}
				if private {
					writeJSON(w, 409, map[string]string{"code": "page_ownership_transfer_required", "error": "workspace OWNER must select a private artifact successor before removing this member"})
					return
				}
			}
			replyPageOwnershipConflict(w, "cannot remove this member: ", needsManual)
			return
		}
		replyInternalError(w, h.logger, "remove member", err)
		return
	}

	// Tell only the departed member's own channel to re-check every open
	// shared preview (generic frame, no page id).
	publishUserAccessRecheck(h.hub, h.logger, []string{memberUserID}, map[string]any{})
	h.presence.memberAccessChanged(workspaceID, memberUserID)
	if guestEnded {
		announceGuestAccountEnded(h.sessions, h.streams, memberUserID)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

type invitationResponse struct {
	ID          string       `json:"id"`
	Status      string       `json:"status"`
	WorkspaceID string       `json:"workspace_id"`
	Email       string       `json:"email"`
	Role        string       `json:"role"`
	InvitedBy   string       `json:"invited_by"`
	ExpiresAt   string       `json:"expires_at"`
	AcceptedAt  *string      `json:"accepted_at"`
	CreatedAt   string       `json:"created_at"`
	Inviter     *inviterUser `json:"inviter,omitempty"`
	// Approved: an instance administrator has checked the person.
	Approved bool `json:"approved"`
	// Delivery (creation and reissue): "email" or "administrator". Contacts
	// are the instance administrators to ask in the second case.
	Delivery string   `json:"delivery,omitempty"`
	Contacts []string `json:"contacts,omitempty"`
	// CancelledByUpgrade: the invitation has to be sent again.
	CancelledByUpgrade bool `json:"cancelled_by_upgrade,omitempty"`
}

type inviterUser struct {
	ID       string  `json:"id"`
	Email    string  `json:"email"`
	FullName *string `json:"full_name"`
}

// ListInvitations returns all pending invitations for the workspace.
// GET /api/v1/workspaces/{workspaceId}/invitations

func (h *WorkspaceHandler) ListInvitations(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT wi.id, wi.workspace_id, wi.email, wi.role, wi.invited_by, wi.token,
			wi.expires_at, wi.accepted_at, wi.created_at, wi.approved_at IS NOT NULL,
			u.id, u.email, u.full_name
		FROM workspace_invitations wi
		JOIN users u ON u.id = wi.invited_by
		WHERE wi.workspace_id = ? AND wi.accepted_at IS NULL
		ORDER BY wi.created_at DESC
	`, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "list invitations", err)
		return
	}
	defer rows.Close()

	var result []invitationResponse
	for rows.Next() {
		var inv invitationResponse
		var inviter inviterUser
		var proof string
		if err := rows.Scan(&inv.ID, &inv.WorkspaceID, &inv.Email, &inv.Role,
			&inv.InvitedBy, &proof, &inv.ExpiresAt, &inv.AcceptedAt, &inv.CreatedAt, &inv.Approved,
			&inviter.ID, &inviter.Email, &inviter.FullName); err != nil {
			replyInternalError(w, h.logger, "scan invitation", err)
			return
		}
		inv.Status = "pending"
		if strings.HasPrefix(proof, "revoked:") {
			inv.Status = "revoked"
			inv.CancelledByUpgrade = strings.HasPrefix(proof, invitationRevokedByUpgrade)
		} else if expires, e := time.Parse(time.RFC3339, inv.ExpiresAt); e != nil || !expires.After(time.Now().UTC()) {
			inv.Status = "expired"
		}
		inv.Inviter = &inviter
		result = append(result, inv)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (invitations)", err)
		return
	}

	if result == nil {
		result = []invitationResponse{}
	}

	writeJSON(w, http.StatusOK, result)
}

type createInvitationRequest struct {
	AccessMode string         `json:"access_mode"`
	Rights     []access.Right `json:"rights"`
	Email      string         `json:"email"`
	Role       string         `json:"role"`
	// ConfirmAdmin repeats that the invited person is to administer the workspace.
	ConfirmAdmin bool `json:"confirm_admin"`
}

func generateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generateToken: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// CreateInvitation creates a new invitation link for the workspace.
// POST /api/v1/workspaces/{workspaceId}/invitations

func (h *WorkspaceHandler) CreateInvitation(w http.ResponseWriter, r *http.Request) {
	if !canRole(RoleFromContext(r.Context()), "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var req createInvitationRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	if inv, ok := h.createInvitation(w, r, req); ok {
		// The code is never part of the answer: see deliverInvitation.
		writeJSON(w, http.StatusCreated, inv)
	}
}

// createInvitation records a pending invitation for this workspace. When it
// reports false it has already answered the request.
func (h *WorkspaceHandler) createInvitation(w http.ResponseWriter, r *http.Request, req createInvitationRequest) (inv invitationResponse, ok bool) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())

	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return inv, false
	}

	if req.Email == "" {
		replyError(w, http.StatusBadRequest, "email is required")
		return inv, false
	}
	if req.Role == "" {
		req.Role = "MEMBER"
	}

	// V-03: Validate role against whitelist and prevent escalation
	validInviteRoles := map[string]bool{"ADMIN": true, "MANAGER": true, "MEMBER": true, "VIEWER": true}
	if !validInviteRoles[req.Role] {
		replyError(w, http.StatusBadRequest, "role must be ADMIN, MANAGER, MEMBER, or VIEWER")
		return inv, false
	}
	if req.Role == "ADMIN" && role != "OWNER" {
		replyError(w, http.StatusForbidden, "Only workspace owner can invite with ADMIN role")
		return inv, false
	}
	if req.Role == "ADMIN" && !req.ConfirmAdmin {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "An Admin manages people, crews, credentials and settings of this workspace. Confirm that this person should.",
			"code":  "admin_confirmation_required",
		})
		return inv, false
	}

	if req.AccessMode == "" {
		req.AccessMode = "trusted"
	}
	if req.AccessMode != "trusted" && req.AccessMode != "restricted" || req.AccessMode == "trusted" && len(req.Rights) > 0 || req.AccessMode == "restricted" && req.Role == "ADMIN" {
		replyError(w, 400, "Guest invitations require a non-administrator role")
		return inv, false
	}
	if req.Rights == nil {
		req.Rights = []access.Right{}
	}

	if user == nil {
		replyError(w, http.StatusUnauthorized, "Authentication required")
		return inv, false
	}
	ctx, publishAudit := withInvitationAudit(r.Context(), h.invitationJournal)
	r = r.WithContext(ctx)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin invitation creation", err)
		return inv, false
	}
	defer tx.Rollback()
	liveRole, err := invitationIssuerRole(r.Context(), tx, user.ID, workspaceID)
	if err == sql.ErrNoRows {
		replyError(w, http.StatusForbidden, "Forbidden")
		return inv, false
	}
	if err != nil {
		replyInternalError(w, h.logger, "check live invitation issuer", err)
		return inv, false
	}
	if req.Role == "ADMIN" && liveRole != "OWNER" {
		replyError(w, http.StatusForbidden, "Only workspace owner can invite with ADMIN role")
		return inv, false
	}
	if err = access.ValidateRights(r.Context(), tx, workspaceID, req.Rights); err != nil {
		h.memberAccessError(w, err)
		return inv, false
	}

	if h.license != nil {
		if err := h.license.CheckMemberLimit(r.Context(), tx, workspaceID); err != nil {
			if license.IsLimitError(err) {
				replyError(w, http.StatusPaymentRequired, err.Error())
				return inv, false
			}
			replyInternalError(w, h.logger, "check member limit for invitation", err)
			return inv, false
		}
	}

	var existingMemberID string
	err = tx.QueryRowContext(r.Context(), `
		SELECT wm.id FROM workspace_members wm
		JOIN users u ON u.id = wm.user_id
		WHERE wm.workspace_id = ? AND lower(u.email) = lower(?)
	`, workspaceID, req.Email).Scan(&existingMemberID)
	if err == nil {
		replyError(w, http.StatusConflict, "User is already a member of this workspace")
		return inv, false
	}
	if err != sql.ErrNoRows {
		replyInternalError(w, h.logger, "check existing member by email", err)
		return inv, false
	}

	var existingInviteID string
	err = tx.QueryRowContext(r.Context(), `
		SELECT id FROM workspace_invitations
		WHERE workspace_id = ? AND lower(email) = lower(?) AND accepted_at IS NULL AND julianday(expires_at) > julianday('now')
	`, workspaceID, req.Email).Scan(&existingInviteID)
	if err == nil {
		replyError(w, http.StatusConflict, "An active invitation already exists for this email")
		return inv, false
	}
	if err != sql.ErrNoRows {
		replyInternalError(w, h.logger, "check existing invitation", err)
		return inv, false
	}

	now := time.Now().UTC()
	expiresAt := now.Add(invitationTTL)
	invID := generateCUID()
	token, err := generateToken()
	token = "wi1_" + token
	if err != nil {
		replyInternalError(w, h.logger, "generate invitation token", err)
		return inv, false
	}

	_, err = tx.ExecContext(r.Context(), `
		INSERT INTO workspace_invitations (id, workspace_id, email, role, invited_by, token, expires_at, created_at,access_mode,rights_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		invID, workspaceID, req.Email, req.Role, user.ID, invitationTokenHash(token),
		expiresAt.Format(time.RFC3339), now.Format(time.RFC3339), req.AccessMode, marshalInvitationRights(req.Rights))
	if err != nil {
		replyInternalError(w, h.logger, "insert invitation", err)
		return inv, false
	}

	if err := appendInvitationAudit(r.Context(), tx, journal.EntryInvitationCreated, workspaceID, user.ID, invID, req.Role, ""); err != nil {
		replyInternalError(w, h.logger, "audit invitation creation", err)
		return inv, false
	}
	if err = tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit invitation creation", err)
		return inv, false
	}
	publishAudit()
	inv = invitationResponse{
		Status:      "pending",
		ID:          invID,
		WorkspaceID: workspaceID,
		Email:       req.Email,
		Role:        req.Role,
		InvitedBy:   user.ID,
		ExpiresAt:   expiresAt.Format(time.RFC3339),
		CreatedAt:   now.Format(time.RFC3339),
		Inviter: &inviterUser{
			ID:       user.ID,
			Email:    user.Email,
			FullName: &user.Name,
		},
	}
	h.deliverInvitation(r.Context(), &inv, token)
	return inv, true
}

// departWorkspaceAuthorized removes a person from a workspace: their pages move first
// (§7.1 rule 1b), then the membership row and every crew membership they held
// there go in one transaction. The OWNER check is the caller's — the
// workspace route refuses to remove an owner at all, the instance route only
// the last one. A *ErrPagesNeedManualTransfer comes back unwrapped so the
// caller can answer 409 and leave the member in place.
//
// alsoInTx run inside the departure's transaction, before it commits; the
// instance route writes its audit entry there so the removal and its record
// land together.
//
// guestEnded reports that the departure removed the last membership of a
// Guest account, which ended the account (endGuestAccountTx). The caller then
// disconnects the person's live connections after the commit.
func departWorkspaceAuthorized(ctx context.Context, db *sql.DB, j journal.Emitter, actorID, workspaceID, memberUserID string, authorize func(*sql.Tx) error, alsoInTx ...func(*sql.Tx) error) (guestEnded bool, err error) {
	// The page transfer comes first, inside the departure's transaction — a
	// precondition, not a cleanup step, exactly as admin_gdpr.go's erasure
	// cascade treats it. A refusal must leave the member in place:
	// proceeding with the DELETE anyway is precisely the "worse than the
	// orphan the rule forbids" state issue #1952 describes — an owner with
	// no standing in the workspace who still owns the page.
	//
	// The departure itself: the pages, the workspace_members row AND every crew
	// membership the user held in this workspace, in one transaction. Both or
	// neither — a member who is workspace-removed but still crew-attached is
	// the exact state issue #1976 reports, and a crash between two separate
	// Execs would manufacture it. The DB opens transactions with
	// _txlock=immediate (internal/database/database.go), so BeginTx takes the
	// write lock up front (same idiom as workspaces_delete.go).
	//
	// Ordering is load-bearing: the crew purge runs AFTER
	// transferDepartingUserPagesTx below, because §7.1 rule 1b's rule 2 ("else
	// the crew the departing user belonged to", resolveTransferTargetCrew in
	// pages_transfer_owner.go) resolves the page's new owner by reading these
	// very rows. Purge them first and rule 2 stops resolving, turning
	// removals that should succeed into 409 refusals.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin member removal tx: %w", err)
	}
	defer tx.Rollback()

	if authorize != nil {
		if err := authorize(tx); err != nil {
			return false, err
		}
	}
	previous, err := memberDepartureSnapshot(ctx, tx, workspaceID, memberUserID)
	if err != nil {
		return false, fmt.Errorf("snapshot departing membership: %w", err)
	}

	// The page transfer runs in the same transaction, first: it reads the
	// crew rows purged below, and it has to roll back with the rest of the
	// departure — a removal that fails (or whose audit entry cannot be
	// written) must not leave the person's pages already handed over.
	transferred, err := transferDepartingUserPagesTx(ctx, tx, workspaceID, memberUserID)
	if err != nil {
		// *ErrPagesNeedManualTransfer passes through for a 409. The refused
		// departure first opens custody of the member's workbooks (see
		// gridcraft_custody.go), after this transaction has let go.
		_ = tx.Rollback()
		return false, recordRefusedDepartureCustody(ctx, db, j, actorID, workspaceID, memberUserID, "member_removal_refused", err)
	}

	removed, err := tx.ExecContext(ctx,
		"DELETE FROM workspace_members WHERE user_id = ? AND workspace_id = ?",
		memberUserID, workspaceID)
	if err != nil {
		return false, fmt.Errorf("delete member: %w", err)
	}
	removedCount, err := removed.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count removed members: %w", err)
	}
	if removedCount != 1 {
		return false, fmt.Errorf("member removal affected %d rows, expected one", removedCount)
	}

	// crew_members has no workspace_id of its own (prisma/schema.prisma:
	// crew_id + user_id only), so the purge is scoped through crews.
	// Unscoped, this would evict the user from crews in every OTHER workspace
	// on the instance. Left behind, these rows keep granting: CrewRoleFromDB
	// (rbac.go) folds a stale crew role into effectiveRole and re-elevates the
	// user if they are ever re-added at a lower role, crew membership alone
	// opens crew-owned pages (pages_authz.go) and crew credentials
	// (credentials_loaders.go). Soft-deleted crews are included deliberately —
	// a departing member should hold no membership row in this workspace at
	// all, whatever state the crew is in.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM crew_members
		WHERE user_id = ?
		  AND crew_id IN (SELECT id FROM crews WHERE workspace_id = ?)
	`, memberUserID, workspaceID); err != nil {
		return false, fmt.Errorf("purge departing member's crew memberships: %w", err)
	}
	if err := leaveGroupChatsTx(ctx, tx, workspaceID, memberUserID); err != nil {
		return false, err
	}
	if err := recordMemberRemovalTx(ctx, tx, workspaceID, memberUserID, actorID); err != nil {
		return false, err
	}
	for _, f := range alsoInTx {
		if err := f(tx); err != nil {
			return false, err
		}
	}
	actorType := journal.ActorUser
	if actorID == "" {
		actorType = journal.ActorSystem
	}
	publishTransfers, err := recordPageOwnerTransfersTx(ctx, tx, j, workspaceID, actorID, memberUserID, transferred)
	if err != nil {
		return false, err
	}
	notify, err := appendAuthorizationAudit(ctx, tx, j, journal.Entry{
		WorkspaceID: workspaceID, Type: journal.EntryMemberRemoved,
		ActorType: actorType, ActorID: actorID, Summary: "Workspace member removed",
		Payload: map[string]any{"subject_user_id": memberUserID, "action": "member_removed", "previous_membership": previous},
	})
	if err != nil {
		return false, fmt.Errorf("audit member removal: %w", err)
	}

	// Audit callbacks run after both deletions and can themselves write.
	// Check the business keys, not only the original row ID: a callback
	// must not restore access under a fresh membership ID before commit.
	var membershipRemains bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM workspace_members WHERE workspace_id=? AND user_id=?)
		OR EXISTS(SELECT 1 FROM crew_members cm JOIN crews c ON c.id=cm.crew_id
			WHERE c.workspace_id=? AND cm.user_id=?)`,
		workspaceID, memberUserID, workspaceID, memberUserID).Scan(&membershipRemains); err != nil {
		return false, fmt.Errorf("verify member removal: %w", err)
	}
	if membershipRemains {
		return false, errors.New("member removal was not preserved through audit callbacks")
	}
	if previous["access_mode"] == "restricted" {
		if guestEnded, err = endGuestAccountTx(ctx, tx, actorID, memberUserID); err != nil {
			return false, fmt.Errorf("end guest account: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit member removal: %w", err)
	}
	if notify != nil {
		notify()
	}
	publishTransfers()
	return guestEnded, nil
}

func marshalInvitationRights(rights []access.Right) string {
	raw, _ := json.Marshal(rights)
	return string(raw)
}
