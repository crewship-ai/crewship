package api

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"errors"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/keeper/governance"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/retention"
	wshub "github.com/crewship-ai/crewship/internal/ws"
)

// InstanceAdminHandler is Admin › People & workspaces: what an instance
// administrator can do across every workspace on the server — add a person,
// give or take access anywhere, create, hand over and delete workspaces,
// suspend an account, reissue a setup link, and name the other instance
// admins. Every route sits behind authedInstance (instance_admin.go), with no
// workspace in the request: the admin need not belong to what they manage.
//
// Every write lands in instance_audit_logs, which outlives the workspace or
// account it names.
type InstanceAdminHandler struct {
	db       *sql.DB
	logger   *slog.Logger
	sessions sessions.Store
	streams  *auth.StreamCredentials
	// presence (#5166): see WorkspaceHandler.presence.
	presence *documentPresenceHub
	journal  journal.Emitter
	hub      *wshub.Hub
}

// NewInstanceAdminHandler wires the instance admin actions. The session store
// must be the one the auth middleware checks, or a suspension would revoke
// rows nothing reads.
func NewInstanceAdminHandler(db *sql.DB, logger *slog.Logger, store sessions.Store, j journal.Emitter, hub *wshub.Hub) *InstanceAdminHandler {
	return &InstanceAdminHandler{db: db, logger: logger, sessions: store, journal: j, hub: hub}
}

// instanceRoles are the workspace roles an instance admin may grant. OWNER is
// among them: minting the first owner of a workspace is exactly what the
// workspace ladder cannot do and this surface exists for.
var instanceRoles = map[string]bool{"OWNER": true, "ADMIN": true, "MANAGER": true, "MEMBER": true, "VIEWER": true}

func normRole(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// errNothingToDo ends an inTx body that found nothing to change; the caller
// answers for it (a 404) instead of a 500.
var errNothingToDo = errors.New("nothing to do")

// inTx runs a one-statement change and its audit entry in one transaction.
// It answers the 500 itself; false means the caller must return (after
// answering for errNothingToDo if the body set that up).
func (h *InstanceAdminHandler) inTx(w http.ResponseWriter, r *http.Request, what string, body func(tx *sql.Tx) error) bool {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, what+": begin", err)
		return false
	}
	defer tx.Rollback() //nolint:errcheck
	if err := body(tx); err != nil {
		if !errors.Is(err, errNothingToDo) {
			replyInternalError(w, h.logger, what, err)
		}
		return false
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, what+": commit", err)
		return false
	}
	return true
}

// isAdminAndLastTx: the target is a named, active instance admin and the last
// one — suspending them would leave nobody.
func (h *InstanceAdminHandler) isAdminAndLastTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var role sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT instance_role FROM users WHERE id = ? AND suspended_at IS NULL`, id).Scan(&role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if role.String != "ADMIN" {
		return false, nil
	}
	return lastActiveInstanceAdminTx(ctx, tx, id)
}

// lastAdminNow is isAdminAndLastTx in a read-only transaction of its own.
func (h *InstanceAdminHandler) lastAdminNow(ctx context.Context, id string) (bool, error) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	return h.isAdminAndLastTx(ctx, tx, id)
}

// ── People ──────────────────────────────────────────────────────────────────

type instanceMembershipInput struct {
	WorkspaceID string `json:"workspace_id"`
	Role        string `json:"role"`
}

type createPersonRequest struct {
	Email       string                    `json:"email"`
	FullName    string                    `json:"full_name"`
	Memberships []instanceMembershipInput `json:"memberships"`
}

type createPersonResponse struct {
	UserID      string                    `json:"user_id"`
	Email       string                    `json:"email"`
	Memberships []instanceMembershipInput `json:"memberships"`
	SetupURL    string                    `json:"setup_url"`
	ExpiresAt   string                    `json:"expires_at"`
}

// CreatePerson creates an account, puts it in any number of workspaces and
// returns a setup link for the admin to pass on. No email is sent and no
// password is chosen by anyone but the person.
// POST /api/v1/admin/instance/people
func (h *InstanceAdminHandler) CreatePerson(w http.ResponseWriter, r *http.Request) {
	var req createPersonRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	email := canonicalEmail(req.Email)
	if email == "" || !strings.Contains(email, "@") {
		replyError(w, http.StatusBadRequest, "a valid email is required")
		return
	}
	seen := map[string]bool{}
	for i, m := range req.Memberships {
		req.Memberships[i].Role = normRole(m.Role)
		if !instanceRoles[req.Memberships[i].Role] {
			replyError(w, http.StatusBadRequest, "role must be one of OWNER, ADMIN, MANAGER, MEMBER, VIEWER")
			return
		}
		if seen[m.WorkspaceID] {
			replyError(w, http.StatusBadRequest, "a workspace may appear only once")
			return
		}
		seen[m.WorkspaceID] = true
	}
	origin := setupLinkOrigin(r)
	if origin == "" {
		replyError(w, http.StatusServiceUnavailable, "cannot determine this instance's URL; set CREWSHIP_PUBLIC_URL")
		return
	}

	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "create person: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	switch _, found, ambiguous, err := lookupUserIDByEmail(ctx, tx, req.Email); {
	case err != nil:
		replyInternalError(w, h.logger, "create person: lookup", err)
		return
	case found || ambiguous:
		// Adding someone who already has an account is a membership change,
		// made from their profile — never a second account or a setup link
		// for an account somebody may already control.
		replyError(w, http.StatusConflict, "an account with this email already exists; add it to a workspace instead")
		return
	}
	for _, m := range req.Memberships {
		if ok, err := liveWorkspaceTx(ctx, tx, m.WorkspaceID); err != nil {
			replyInternalError(w, h.logger, "create person: workspace", err)
			return
		} else if !ok {
			replyError(w, http.StatusNotFound, "workspace not found: "+m.WorkspaceID)
			return
		}
	}

	userID := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339)
	var fullName any
	if n := strings.TrimSpace(req.FullName); n != "" {
		fullName = n
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO users (id, email, full_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		userID, email, fullName, now, now); err != nil {
		replyInternalError(w, h.logger, "create person: insert", err)
		return
	}
	for _, m := range req.Memberships {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), m.WorkspaceID, userID, m.Role, now, now); err != nil {
			replyInternalError(w, h.logger, "create person: membership", err)
			return
		}
	}
	raw, expires, err := issueSetupTokenTx(ctx, tx, email)
	if err != nil {
		replyInternalError(w, h.logger, "create person: setup token", err)
		return
	}
	if err := auditInstance(ctx, r, tx, "instance.user_created", "user", userID, "", map[string]any{
		"email": email, "memberships": req.Memberships,
	}); err != nil {
		replyInternalError(w, h.logger, "create person: audit", err)
		return
	}
	// One row per workspace too, so each workspace's trail shows who joined
	// it and how, not only the person's.
	for _, m := range req.Memberships {
		if err := auditInstance(ctx, r, tx, "instance.member_added", "workspace_member", userID, m.WorkspaceID, map[string]any{"role": m.Role, "via": "user_created"}); err != nil {
			replyInternalError(w, h.logger, "create person: audit", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "create person: commit", err)
		return
	}
	if req.Memberships == nil {
		req.Memberships = []instanceMembershipInput{}
	}
	writeJSON(w, http.StatusCreated, createPersonResponse{
		UserID: userID, Email: email, Memberships: req.Memberships,
		SetupURL: setupLinkURL(origin, raw), ExpiresAt: expires.Format(time.RFC3339),
	})
}

// person loads the {userId} a person action is about, or answers 404.
func (h *InstanceAdminHandler) person(w http.ResponseWriter, r *http.Request) (id, email string, ok bool) {
	id = strings.TrimSpace(r.PathValue("userId"))
	err := h.db.QueryRowContext(r.Context(), `SELECT email FROM users WHERE id = ?`, id).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) || id == "" {
		replyError(w, http.StatusNotFound, "user not found")
		return "", "", false
	}
	if err != nil {
		replyInternalError(w, h.logger, "instance admin: user lookup", err)
		return "", "", false
	}
	return id, email, true
}

type suspendRequest struct {
	Reason string `json:"reason"`
}

// Suspend blocks an account: no sign-in, no token refresh, no CLI token, and
// every open session ends now. Memberships stay, so Reactivate restores
// exactly what the person had.
// POST /api/v1/admin/instance/people/{userId}/suspend
func (h *InstanceAdminHandler) Suspend(w http.ResponseWriter, r *http.Request) {
	actor := UserFromContext(r.Context())
	if actor == nil || actor.ID == "" {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	id, _, ok := h.person(w, r)
	if !ok {
		return
	}
	var req suspendRequest
	if r.ContentLength != 0 {
		if err := readJSON(r, &req); err != nil {
			replyError(w, http.StatusBadRequest, "Invalid JSON body")
			return
		}
	}
	if actor.ID == id {
		replyError(w, http.StatusConflict, "you cannot suspend your own account")
		return
	}
	if owner, err := isInstanceOwner(r.Context(), h.db, id); err != nil {
		replyInternalError(w, h.logger, "instance admin: owner lookup", err)
		return
	} else if owner {
		replyError(w, http.StatusConflict, "this account is the instance owner (CREWSHIP_OWNER_EMAIL) and cannot be suspended")
		return
	}
	ctx := r.Context()
	now := time.Now().UTC().Format(time.RFC3339)
	var reason any
	if s := strings.TrimSpace(req.Reason); s == database.AccountReviewReason {
		replyError(w, http.StatusBadRequest, "this reason is reserved for the upgrade; give another one")
		return
	} else if s != "" {
		reason = s
	}
	// The last active admin stays: someone must be left who can undo this.
	// Checked here, before any session ends, and again inside the change.
	if l, err := h.lastAdminNow(ctx, id); err != nil {
		replyInternalError(w, h.logger, "suspend: admin count", err)
		return
	} else if l {
		replyError(w, http.StatusConflict, errLastInstanceAdmin.Error())
		return
	}
	// Order: the sessions end first, then the suspension, the CLI tokens and
	// the audit entry commit together. Sessions live in their own store and
	// cannot join the transaction; ending them is harmless on its own (the
	// person signs in again), so a failure after it leaves nothing half-done
	// that matters. The reverse order could commit a suspension whose open
	// sessions keep working.
	var revoked int64
	if h.sessions != nil {
		n, err := h.sessions.RevokeAllForUser(ctx, id, reasonAdminRevoke)
		if err != nil {
			replyInternalError(w, h.logger, "suspend: revoke sessions", err)
			return
		}
		revoked = n
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "suspend: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	if l, err := h.isAdminAndLastTx(ctx, tx, id); err != nil {
		replyInternalError(w, h.logger, "suspend: admin count", err)
		return
	} else if l {
		replyError(w, http.StatusConflict, errLastInstanceAdmin.Error())
		return
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET suspended_at = ?, suspended_reason = ? WHERE id = ?`, now, reason, id); err != nil {
		replyInternalError(w, h.logger, "suspend", err)
		return
	}
	// Durable: a suspension lifted before a run's next step still stops it.
	if err := MarkAccessRevokedTx(ctx, tx, id); err != nil {
		replyInternalError(w, h.logger, "suspend: access revocation marker", err)
		return
	}
	// Suspension only removes access, so it proceeds with a broken chain tail.
	auditCtx := withSecurityAuditFallback(ctx)
	ids, err := revokeCLITokensAuditedTx(auditCtx, tx, actor.ID, id, now)
	if err != nil {
		replyInternalError(w, h.logger, "suspend: revoke CLI tokens and audit", err)
		return
	}
	tokens := int64(len(ids))
	if err := auditInstance(auditCtx, r, tx, "instance.user_suspended", "user", id, "", map[string]any{
		"reason": req.Reason, "sessions_revoked": revoked, "cli_tokens_revoked": tokens,
	}); err != nil {
		replyInternalError(w, h.logger, "suspend: audit", err)
		return
	}
	if err := ackCLITokenRevocationsTx(ctx, tx, ids, id, now); err != nil {
		replyInternalError(w, h.logger, "suspend: acknowledge CLI tokens", err)
		return
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "suspend: commit", err)
		return
	}
	if h.streams != nil {
		h.streams.NotifyAccountRevoked(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user_id": id, "suspended_at": now, "sessions_revoked": revoked, "cli_tokens_revoked": tokens,
	})
}

// Reactivate lifts a suspension. Sessions and CLI tokens ended by it stay
// ended; the person signs in again.
// POST /api/v1/admin/instance/people/{userId}/reactivate
func (h *InstanceAdminHandler) Reactivate(w http.ResponseWriter, r *http.Request) {
	id, _, ok := h.person(w, r)
	if !ok {
		return
	}
	if !h.inTx(w, r, "reactivate", func(tx *sql.Tx) error {
		if review, err := openAccountReviewTx(r.Context(), tx, id); err != nil {
			return err
		} else if review == "suspended" {
			// Its password may be somebody else's, so lifting the suspension
			// alone would let them back in.
			replyError(w, http.StatusConflict, "the upgrade suspended this account; check the person and renew their access instead")
			return errNothingToDo
		}
		if _, err := tx.ExecContext(r.Context(),
			`UPDATE users SET suspended_at = NULL, suspended_reason = NULL WHERE id = ?`, id); err != nil {
			return err
		}
		return auditInstance(r.Context(), r, tx, "instance.user_reactivated", "user", id, "", nil)
	}) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// IssueSetupLink mints a fresh setup link for an account nobody controls yet,
// replacing any earlier one. The plaintext is never stored, which is why the
// "copy link" in the UI is really "issue a new link".
// POST /api/v1/admin/instance/people/{userId}/setup-link
func (h *InstanceAdminHandler) IssueSetupLink(w http.ResponseWriter, r *http.Request) {
	id, email, ok := h.person(w, r)
	if !ok {
		return
	}
	origin := setupLinkOrigin(r)
	if origin == "" {
		replyError(w, http.StatusServiceUnavailable, "cannot determine this instance's URL; set CREWSHIP_PUBLIC_URL")
		return
	}
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "setup link: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	claimed, err := accountClaimedTx(ctx, tx, id)
	if err != nil {
		replyInternalError(w, h.logger, "setup link: claimed check", err)
		return
	}
	var suspended bool
	if err := tx.QueryRowContext(ctx, `SELECT suspended_at IS NOT NULL FROM users WHERE id=?`, id).Scan(&suspended); err != nil {
		replyInternalError(w, h.logger, "setup link: suspended check", err)
		return
	}
	if suspended {
		replyError(w, http.StatusConflict, "this account is suspended; reactivate it first")
		return
	}
	if claimed {
		// See accountClaimedTx: a setup token for a controlled account is a
		// takeover. The person resets their own password instead.
		replyError(w, http.StatusConflict, "this person already signs in; they can reset their own password")
		return
	}
	raw, expires, err := issueSetupTokenTx(ctx, tx, email)
	if err != nil {
		replyInternalError(w, h.logger, "setup link: token", err)
		return
	}
	if err := auditInstance(ctx, r, tx, "instance.setup_link_issued", "user", id, "", nil); err != nil {
		replyInternalError(w, h.logger, "setup link: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "setup link: commit", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"user_id": id, "setup_url": setupLinkURL(origin, raw), "expires_at": expires.Format(time.RFC3339),
	})
}

// RevokeSetupLink voids a pending setup link, e.g. one sent to the wrong
// place. 404 when there is none.
// DELETE /api/v1/admin/instance/people/{userId}/setup-link
func (h *InstanceAdminHandler) RevokeSetupLink(w http.ResponseWriter, r *http.Request) {
	id, email, ok := h.person(w, r)
	if !ok {
		return
	}
	none := false
	if !h.inTx(w, r, "revoke setup link", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(r.Context(),
			`DELETE FROM verification_tokens WHERE identifier = ? AND purpose = 'account_setup'`, email)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			none = true
			return errNothingToDo
		}
		return auditInstance(r.Context(), r, tx, "instance.setup_link_revoked", "user", id, "", nil)
	}) {
		if none {
			replyError(w, http.StatusNotFound, "no pending setup link")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Instance admins ─────────────────────────────────────────────────────────

// GrantAdmin names a person an instance administrator.
//
// Both sides are read again in the transaction that makes the grant: the
// actor must still administer the instance (another admin may have removed
// or suspended them since the gate let the request in), and the person must
// be an active account that is nobody's guest — a guest membership is the
// narrowest access there is, and instance power would sit over all of it.
// PUT /api/v1/admin/instance/admins/{userId}
func (h *InstanceAdminHandler) GrantAdmin(w http.ResponseWriter, r *http.Request) {
	id, _, ok := h.person(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	actorID := ""
	if actor := UserFromContext(ctx); actor != nil {
		actorID = actor.ID
	}
	errDenied := errors.New("active instance administrator required")
	errSuspended := errors.New("reactivate this account before making it an instance admin")
	errGuest := errors.New("this account is a guest in a workspace; a guest cannot be an instance admin")
	err := func() error {
		tx, err := h.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck
		if ok, err := activeInstanceAdminTx(ctx, tx, actorID); err != nil {
			return err
		} else if !ok || !canScope(ctx, scopeInstanceAdmin) {
			return errDenied
		}
		var suspended sql.NullString
		var guest bool
		if err := tx.QueryRowContext(ctx, `SELECT suspended_at,
			EXISTS(SELECT 1 FROM workspace_members WHERE user_id=users.id AND access_mode='restricted')
			FROM users WHERE id = ?`, id).Scan(&suspended, &guest); err != nil {
			return err
		}
		if suspended.Valid {
			return errSuspended
		}
		if guest {
			return errGuest
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET instance_role = 'ADMIN' WHERE id = ?`, id); err != nil {
			return err
		}
		if err := auditInstance(ctx, r, tx, "instance.admin_granted", "user", id, "", nil); err != nil {
			return err
		}
		return tx.Commit()
	}()
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errDenied):
		replyError(w, http.StatusForbidden, "Only an instance administrator can do this")
	case errors.Is(err, errSuspended), errors.Is(err, errGuest):
		replyError(w, http.StatusConflict, err.Error())
	default:
		replyInternalError(w, h.logger, "grant admin", err)
	}
}

// activeInstanceAdminTx re-reads, in the change's transaction, whether
// actorID still administers the instance: an active account that is nobody's
// guest and is either the env owner or a named admin. It never runs the
// one-time bootstrap; the gate that admitted the request already did.
func activeInstanceAdminTx(ctx context.Context, tx *sql.Tx, actorID string) (bool, error) {
	if actorID == "" {
		return false, nil
	}
	var instanceRole sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT instance_role FROM users
		WHERE id=? AND suspended_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM workspace_members WHERE user_id=users.id AND access_mode='restricted')`, actorID).Scan(&instanceRole)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, err := isInstanceOwner(ctx, tx, actorID)
	if err != nil {
		return false, err
	}
	return owner || instanceRole.String == "ADMIN", nil
}

// RevokeAdmin removes a named instance administrator. Nobody removes
// themselves (another admin does, so there is always one who saw it), and
// the env owner is not in this list to remove.
// DELETE /api/v1/admin/instance/admins/{userId}
func (h *InstanceAdminHandler) RevokeAdmin(w http.ResponseWriter, r *http.Request) {
	id, _, ok := h.person(w, r)
	if !ok {
		return
	}
	if actor := UserFromContext(r.Context()); actor != nil && actor.ID == id {
		replyError(w, http.StatusConflict, "another instance admin has to remove you")
		return
	}
	if owner, err := isInstanceOwner(r.Context(), h.db, id); err != nil {
		replyInternalError(w, h.logger, "instance admin: owner lookup", err)
		return
	} else if owner {
		replyError(w, http.StatusConflict, "this account is the instance owner (CREWSHIP_OWNER_EMAIL); change the server's environment instead")
		return
	}
	notNamed, last := false, false
	if !h.inTx(w, r, "revoke admin", func(tx *sql.Tx) error {
		// Someone must be left who can undo this, also when two admins
		// remove each other at the same moment.
		if l, err := lastActiveInstanceAdminTx(r.Context(), tx, id); err != nil {
			return err
		} else if l {
			last = true
			return errNothingToDo
		}
		res, err := tx.ExecContext(r.Context(), `UPDATE users SET instance_role = NULL WHERE id = ? AND instance_role IS NOT NULL`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			notNamed = true
			return errNothingToDo
		}
		return auditInstance(r.Context(), r, tx, "instance.admin_revoked", "user", id, "", nil)
	}) {
		switch {
		case last:
			replyError(w, http.StatusConflict, errLastInstanceAdmin.Error())
		case notNamed:
			replyError(w, http.StatusNotFound, "this person is not a named instance admin")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Memberships ─────────────────────────────────────────────────────────────

type setMembershipRequest struct {
	Role string `json:"role"`
}

// SetMembership gives a person access to a workspace, or changes their role
// there. Unlike the workspace route, the ladder does not apply: an instance
// admin may make someone OWNER. The last OWNER cannot be demoted — hand the
// workspace over first.
// PUT /api/v1/admin/instance/workspaces/{workspaceId}/members/{userId}
func (h *InstanceAdminHandler) SetMembership(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(r.PathValue("workspaceId"))
	userID, _, ok := h.person(w, r)
	if !ok {
		return
	}
	var req setMembershipRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	role := normRole(req.Role)
	if !instanceRoles[role] {
		replyError(w, http.StatusBadRequest, "role must be one of OWNER, ADMIN, MANAGER, MEMBER, VIEWER")
		return
	}
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "set membership: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	if live, err := liveWorkspaceTx(ctx, tx, wsID); err != nil {
		replyInternalError(w, h.logger, "set membership: workspace", err)
		return
	} else if !live {
		replyError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if err := administratorAccountEligible(ctx, tx, userID, role); err != nil {
		if errors.Is(err, errGuestAdministrator) {
			writeJSON(w, http.StatusConflict, invitationConflict(err))
		} else {
			replyInternalError(w, h.logger, "administrator eligibility", err)
		}
		return
	}
	var current, mode string
	now := time.Now().UTC().Format(time.RFC3339)
	created := false
	switch err := tx.QueryRowContext(ctx,
		`SELECT role,access_mode FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wsID, userID).Scan(&current, &mode); {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			uuid.NewString(), wsID, userID, role, now, now); err != nil {
			replyInternalError(w, h.logger, "set membership: insert", err)
			return
		}
		if err := leaveGroupChatsTx(ctx, tx, wsID, userID); err != nil {
			replyInternalError(w, h.logger, "set membership", err)
			return
		}
		created = true
	case err != nil:
		replyInternalError(w, h.logger, "set membership: lookup", err)
		return
	default:
		if mode == "restricted" && (role == "ADMIN" || role == "OWNER") {
			replyError(w, 409, "Restore trusted access explicitly before promoting a Guest to administrator")
			return
		}
		if current == "OWNER" && role != "OWNER" {
			if last, err := lastOwnerTx(ctx, tx, wsID, userID); err != nil {
				replyInternalError(w, h.logger, "set membership: owner count", err)
				return
			} else if last {
				replyError(w, http.StatusConflict, "this is the workspace's only owner; transfer ownership first")
				return
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE workspace_members SET role = ?, updated_at = ? WHERE workspace_id = ? AND user_id = ?`,
			role, now, wsID, userID); err != nil {
			replyInternalError(w, h.logger, "set membership: update", err)
			return
		}
	}
	action := "instance.member_role_changed"
	if created {
		action = "instance.member_added"
	}
	if err := auditInstance(ctx, r, tx, action, "workspace_member", userID, wsID, map[string]any{"role": role, "previous_role": current}); err != nil {
		replyInternalError(w, h.logger, "set membership: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "set membership: commit", err)
		return
	}
	h.presence.memberAccessChanged(wsID, userID)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"workspace_id": wsID, "user_id": userID, "role": role, "created": created})
}

// RemoveMembership takes a person out of a workspace. Their pages move first,
// exactly as when a workspace admin removes them; the last OWNER stays.
// DELETE /api/v1/admin/instance/workspaces/{workspaceId}/members/{userId}
func (h *InstanceAdminHandler) RemoveMembership(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(r.PathValue("workspaceId"))
	userID := strings.TrimSpace(r.PathValue("userId"))
	ctx := r.Context()
	actorID := ""
	if a := UserFromContext(ctx); a != nil {
		actorID = a.ID
	}
	var role string
	errDenied := errors.New("active instance administrator required")
	errMissingMember := errors.New("not a member of this workspace")
	errLastOwner := errors.New("this is the workspace's only owner; transfer ownership first")
	authorize := func(tx *sql.Tx) error {
		// Middleware has already performed any one-time bootstrap. Re-read
		// authority under the departure's writer lock instead of bootstrapping
		// again or trusting the request's earlier instance-admin admission.
		if actorID == "" || !canScope(ctx, scopeInstanceAdmin) {
			return errDenied
		}
		var instanceRole sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT instance_role FROM users
			WHERE id=? AND suspended_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM workspace_members WHERE user_id=users.id AND access_mode='restricted')`, actorID).Scan(&instanceRole)
		if errors.Is(err, sql.ErrNoRows) {
			return errDenied
		}
		if err != nil {
			return err
		}
		owner, err := isInstanceOwner(ctx, tx, actorID)
		if err != nil {
			return err
		}
		if !owner && instanceRole.String != "ADMIN" {
			return errDenied
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT role FROM workspace_members WHERE workspace_id=? AND user_id=?`, wsID, userID).Scan(&role); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errMissingMember
			}
			return err
		}
		if role == "OWNER" {
			last, err := lastOwnerTx(ctx, tx, wsID, userID)
			if err != nil {
				return err
			}
			if last {
				return errLastOwner
			}
		}
		return nil
	}
	audit := func(tx *sql.Tx) error {
		return auditInstance(ctx, r, tx, "instance.member_removed", "workspace_member", userID, wsID, map[string]any{"role": role})
	}
	guestEnded, err := departWorkspaceAuthorized(ctx, h.db, h.journal, actorID, wsID, userID, authorize, audit)
	if err != nil {
		switch {
		case errors.Is(err, errDenied):
			replyError(w, http.StatusForbidden, errDenied.Error())
			return
		case errors.Is(err, errMissingMember):
			replyError(w, http.StatusNotFound, errMissingMember.Error())
			return
		case errors.Is(err, errLastOwner):
			replyError(w, http.StatusConflict, errLastOwner.Error())
			return
		}
		var needsManual *ErrPagesNeedManualTransfer
		if errors.As(err, &needsManual) {
			if !isInstanceAdmin(r, h.db) {
				replyError(w, http.StatusForbidden, "active instance administrator required")
				return
			}
			replyInstancePageOwnershipConflict(w, needsManual)
			return
		}
		replyInternalError(w, h.logger, "remove membership", err)
		return
	}
	h.presence.memberAccessChanged(wsID, userID)
	if guestEnded {
		announceGuestAccountEnded(h.sessions, h.streams, userID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Workspaces ──────────────────────────────────────────────────────────────

type createInstanceWorkspaceRequest struct {
	Name              string  `json:"name"`
	Slug              string  `json:"slug"`
	OwnerUserID       string  `json:"owner_user_id"`
	PreferredLanguage *string `json:"preferred_language"`
}

// CreateWorkspace creates a workspace owned by the person named — not by the
// admin, who is not added to it.
// POST /api/v1/admin/instance/workspaces
func (h *InstanceAdminHandler) CreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req createInstanceWorkspaceRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Slug = strings.TrimSpace(req.Slug)
	if len(req.Name) < 2 || len(req.Name) > 100 {
		replyError(w, http.StatusBadRequest, "name must be 2-100 characters")
		return
	}
	if len(req.Slug) < 2 || len(req.Slug) > 50 {
		replyError(w, http.StatusBadRequest, "slug must be 2-50 characters")
		return
	}
	if req.PreferredLanguage != nil && *req.PreferredLanguage != "" {
		resolved, err := resolveLanguage(*req.PreferredLanguage)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.PreferredLanguage = &resolved
	}
	ctx := r.Context()
	var suspended sql.NullString
	switch err := h.db.QueryRowContext(ctx, `SELECT suspended_at FROM users WHERE id = ?`, req.OwnerUserID).Scan(&suspended); {
	case errors.Is(err, sql.ErrNoRows):
		replyError(w, http.StatusBadRequest, "owner_user_id must name an existing account")
		return
	case err != nil:
		replyInternalError(w, h.logger, "create workspace: owner", err)
		return
	case suspended.Valid:
		replyError(w, http.StatusConflict, "the chosen owner is suspended")
		return
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "create workspace: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	if err := administratorAccountEligible(ctx, tx, req.OwnerUserID, "OWNER"); err != nil {
		if errors.Is(err, errGuestAdministrator) {
			writeJSON(w, http.StatusConflict, invitationConflict(err))
		} else {
			replyInternalError(w, h.logger, "owner eligibility", err)
		}
		return
	}
	if replyWorkspaceSlugError(w, h.logger, checkWorkspaceSlugNotID(ctx, tx, req.Slug)) {
		return
	}
	var taken string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM workspaces WHERE slug = ?`, req.Slug).Scan(&taken); err == nil {
		replyErrorCode(w, http.StatusConflict, "Workspace slug already taken", errCodeWorkspaceSlugTaken, "slug")
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		replyInternalError(w, h.logger, "create workspace: slug", err)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	wsID := generateCUID()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO workspaces (id, name, slug, preferred_language, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		wsID, req.Name, req.Slug, req.PreferredLanguage, now, now); err != nil {
		if isUniqueViolationOn(err, "workspaces.slug") {
			replyErrorCode(w, http.StatusConflict, "Workspace slug already taken", errCodeWorkspaceSlugTaken, "slug")
			return
		}
		replyInternalError(w, h.logger, "create workspace: insert", err)
		return
	}
	if err := retention.ApplyDefaults(ctx, tx, wsID); err != nil {
		replyInternalError(w, h.logger, "create workspace: retention defaults", err)
		return
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES (?, ?, ?, 'OWNER', ?, ?)`,
		generateCUID(), wsID, req.OwnerUserID, now, now); err != nil {
		replyInternalError(w, h.logger, "create workspace: owner membership", err)
		return
	}
	// The new workspace's own copy of the Keeper defaults (a template).
	if err := governance.SeedWorkspace(ctx, tx, wsID); err != nil {
		replyInternalError(w, h.logger, "create workspace: keeper template", err)
		return
	}
	if err := auditInstance(ctx, r, tx, "instance.workspace_created", "workspace", wsID, wsID, map[string]any{
		"name": req.Name, "slug": req.Slug, "owner_user_id": req.OwnerUserID,
	}); err != nil {
		replyInternalError(w, h.logger, "create workspace: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "create workspace: commit", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": wsID, "name": req.Name, "slug": req.Slug, "owner_user_id": req.OwnerUserID, "created_at": now,
	})
}

type transferOwnershipRequest struct {
	UserID string `json:"user_id"`
}

// TransferOwnership makes a member the workspace's owner; every previous
// owner becomes an ADMIN, so the workspace keeps exactly one.
// POST /api/v1/admin/instance/workspaces/{workspaceId}/transfer-ownership
func (h *InstanceAdminHandler) TransferOwnership(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(r.PathValue("workspaceId"))
	var req transferOwnershipRequest
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.UserID) == "" {
		replyError(w, http.StatusBadRequest, "user_id is required")
		return
	}
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "transfer: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	if live, err := liveWorkspaceTx(ctx, tx, wsID); err != nil {
		replyInternalError(w, h.logger, "transfer: workspace", err)
		return
	} else if !live {
		replyError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if err := administratorAccountEligible(ctx, tx, req.UserID, "OWNER"); err != nil {
		if errors.Is(err, errGuestAdministrator) {
			writeJSON(w, http.StatusConflict, invitationConflict(err))
		} else {
			replyInternalError(w, h.logger, "owner eligibility", err)
		}
		return
	}
	var role, mode string
	switch err := tx.QueryRowContext(ctx,
		`SELECT role,access_mode FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, wsID, req.UserID).Scan(&role, &mode); {
	case errors.Is(err, sql.ErrNoRows):
		replyError(w, http.StatusConflict, "the new owner must already be a member of the workspace")
		return
	case err != nil:
		replyInternalError(w, h.logger, "transfer: member", err)
		return
	}
	if mode == "restricted" {
		replyError(w, 409, "Restore trusted access explicitly before transferring ownership to a Guest")
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	var previous []string
	rows, err := tx.QueryContext(ctx,
		`SELECT user_id FROM workspace_members WHERE workspace_id = ? AND role = 'OWNER' AND user_id != ?`, wsID, req.UserID)
	if err != nil {
		replyInternalError(w, h.logger, "transfer: owners", err)
		return
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "transfer: scan owner", err)
			return
		}
		previous = append(previous, id)
	}
	rows.Close()
	if _, err := tx.ExecContext(ctx,
		`UPDATE workspace_members SET role = 'ADMIN', updated_at = ? WHERE workspace_id = ? AND role = 'OWNER' AND user_id != ?`,
		now, wsID, req.UserID); err != nil {
		replyInternalError(w, h.logger, "transfer: demote", err)
		return
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE workspace_members SET role = 'OWNER', updated_at = ? WHERE workspace_id = ? AND user_id = ?`,
		now, wsID, req.UserID); err != nil {
		replyInternalError(w, h.logger, "transfer: promote", err)
		return
	}
	if previous == nil {
		previous = []string{}
	}
	if err := auditInstance(ctx, r, tx, "instance.workspace_ownership_transferred", "workspace", wsID, wsID, map[string]any{
		"new_owner_user_id": req.UserID, "previous_owner_user_ids": previous,
	}); err != nil {
		replyInternalError(w, h.logger, "transfer: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "transfer: commit", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspace_id": wsID, "owner_user_id": req.UserID, "previous_owner_user_ids": previous})
}

type updateInstanceWorkspaceRequest struct {
	Name *string `json:"name"`
	Kind *string `json:"kind"`
}

// UpdateWorkspace renames any workspace, or says what it is for (team or
// personal), on its owner's behalf: the workspace's own settings are open
// only to its members, and an instance admin is usually not one. The slug
// stays — links and the CLI address the workspace by it.
// PATCH /api/v1/admin/instance/workspaces/{workspaceId}
func (h *InstanceAdminHandler) UpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(r.PathValue("workspaceId"))
	var req updateInstanceWorkspaceRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.Name == nil && req.Kind == nil {
		replyError(w, http.StatusBadRequest, "name or kind is required")
		return
	}
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if len(n) < 2 || len(n) > 100 {
			replyError(w, http.StatusBadRequest, "name must be 2-100 characters")
			return
		}
		req.Name = &n
	}
	if req.Kind != nil && *req.Kind != "team" && *req.Kind != "personal" {
		replyError(w, http.StatusBadRequest, "kind must be team or personal")
		return
	}
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "update workspace: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	var name, slug, kind string
	err = tx.QueryRowContext(ctx, `SELECT name, slug, kind FROM workspaces WHERE id = ? AND deleted_at IS NULL`, wsID).Scan(&name, &slug, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "update workspace: lookup", err)
		return
	}
	changes := map[string]any{}
	if req.Name != nil && *req.Name != name {
		changes["name"] = map[string]string{"from": name, "to": *req.Name}
		name = *req.Name
	}
	if req.Kind != nil && *req.Kind != kind {
		changes["kind"] = map[string]string{"from": kind, "to": *req.Kind}
		kind = *req.Kind
	}
	if len(changes) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET name = ?, kind = ?, updated_at = ? WHERE id = ?`,
			name, kind, time.Now().UTC().Format(time.RFC3339), wsID); err != nil {
			replyInternalError(w, h.logger, "update workspace", err)
			return
		}
		if err := auditInstance(ctx, r, tx, "instance.workspace_updated", "workspace", wsID, wsID, changes); err != nil {
			replyInternalError(w, h.logger, "update workspace: audit", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "update workspace: commit", err)
		return
	}
	if len(changes) > 0 {
		broadcastWorkspaceEvent(h.hub, wsID, "workspace.updated", map[string]string{"workspace_id": wsID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": wsID, "name": name, "slug": slug, "kind": kind})
}

// DeleteWorkspace deletes any workspace, confirmed by typing its slug. The
// workspace route's "not your only workspace" guard is a self-service rule;
// an instance admin deletes on someone else's behalf.
// DELETE /api/v1/admin/instance/workspaces/{workspaceId}
func (h *InstanceAdminHandler) DeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	wsID := strings.TrimSpace(r.PathValue("workspaceId"))
	var req deleteWorkspaceRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	ctx := r.Context()
	var slug, name string
	err := h.db.QueryRowContext(ctx, `SELECT slug, name FROM workspaces WHERE id = ? AND deleted_at IS NULL`, wsID).Scan(&slug, &name)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "delete workspace: lookup", err)
		return
	}
	if req.ConfirmSlug != slug {
		replyError(w, http.StatusBadRequest, "confirm_slug does not match the workspace slug")
		return
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "delete workspace: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	guests, err := workspaceGuestsTx(ctx, tx, wsID)
	if err != nil {
		replyInternalError(w, h.logger, "delete workspace: snapshot guests", err)
		return
	}
	crewIDs, err := softDeleteWorkspaceTx(ctx, tx, wsID, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		replyInternalError(w, h.logger, "delete workspace", err)
		return
	}
	actorID := ""
	if a := UserFromContext(ctx); a != nil {
		actorID = a.ID
	}
	endedGuests, err := endWorkspaceGuestsTx(ctx, tx, actorID, guests)
	if err != nil {
		replyInternalError(w, h.logger, "delete workspace: end guests", err)
		return
	}
	if err := auditInstance(ctx, r, tx, "instance.workspace_deleted", "workspace", wsID, wsID, map[string]any{
		"name": name, "slug": slug, "crews": len(crewIDs),
	}); err != nil {
		replyInternalError(w, h.logger, "delete workspace: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "delete workspace: commit", err)
		return
	}
	for _, cid := range crewIDs {
		broadcastWorkspaceEvent(h.hub, wsID, "crew.deleted", map[string]string{"id": cid})
	}
	broadcastWorkspaceEvent(h.hub, wsID, "workspace.deleted", map[string]string{"id": wsID, "slug": slug})
	h.presence.workspaceGone(wsID)
	for _, guest := range endedGuests {
		announceGuestAccountEnded(h.sessions, h.streams, guest)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── Audit ───────────────────────────────────────────────────────────────────

type instanceAuditRow struct {
	ID                string  `json:"id"`
	UserID            *string `json:"user_id"`
	UserEmail         *string `json:"user_email"`
	Action            string  `json:"action"`
	EntityType        string  `json:"entity_type"`
	EntityID          *string `json:"entity_id"`
	TargetWorkspaceID *string `json:"target_workspace_id"`
	Metadata          string  `json:"metadata"`
	CreatedAt         string  `json:"created_at"`
	Integrity         string  `json:"integrity"`
}

// AuditLog lists instance-level actions, newest first. ?limit= (default 100,
// max 500) and ?entity_id= narrow it to one person or workspace.
// GET /api/v1/admin/instance/audit
func (h *InstanceAdminHandler) AuditLog(w http.ResponseWriter, r *http.Request) {
	keys, keyErr := journal.SigningKeysForContext(r.Context())
	if keyErr != nil {
		replyInternalError(w, h.logger, "load audit verification keys", keyErr)
		return
	}
	anchor, err := latestInstanceAuditCheckpoint(r.Context(), h.db, keys)
	if err != nil {
		replyInternalError(w, h.logger, "read audit checkpoint", err)
		return
	}
	checkpointSeq := int64(0)
	if anchor != nil {
		checkpointSeq = anchor.OldTailSeq + 1
	}
	provenFailure, failedSeq := false, int64(0)
	limit := 100
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = min(v, 500)
	}
	q := `SELECT ` + instanceAuditColumns + `,` + instanceAuditChainColumns + `,u.email FROM instance_audit_logs a` + instanceAuditPredecessor + ` LEFT JOIN users u ON u.id = a.user_id`
	var args []any
	if e := strings.TrimSpace(r.URL.Query().Get("entity_id")); e != "" {
		q += ` WHERE a.entity_id = ? OR a.target_workspace_id = ?`
		args = append(args, e, e)
	}
	q += ` ORDER BY a.created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := h.db.QueryContext(r.Context(), q, args...)
	if err != nil {
		replyInternalError(w, h.logger, "instance audit", err)
		return
	}
	defer rows.Close()
	out := []instanceAuditRow{}
	for rows.Next() {
		var a instanceAuditRow
		var fields journal.InstanceAuditFields
		var proof instanceAuditProof
		args := append(proof.scanArgs(&fields), &a.UserEmail)
		if err := rows.Scan(args...); err != nil {
			replyInternalError(w, h.logger, "instance audit: scan", err)
			return
		}
		a.ID = fields.ID
		a.Action = fields.Action
		a.EntityType = fields.EntityType
		a.CreatedAt = fields.CreatedAt
		ptr := func(v sql.NullString) *string {
			if !v.Valid {
				return nil
			}
			return &v.String
		}
		a.UserID = ptr(fields.UserID)
		a.EntityID = ptr(fields.EntityID)
		a.TargetWorkspaceID = ptr(fields.TargetWorkspaceID)
		a.Metadata = "{}"
		if fields.Metadata.Valid {
			a.Metadata = fields.Metadata.String
		}
		a.Integrity = proof.integrityWithKeys(keys, fields)
		if anchor != nil && anchor.HistoricalStatus != "verified" && proof.seq.Valid && proof.seq.Int64 < checkpointSeq && a.Integrity != "entry_verified" {
			a.Integrity = anchor.HistoricalStatus
		}
		if (anchor == nil || proof.seq.Int64 >= checkpointSeq) && a.Integrity == "invalid" {
			expected, macErr := journal.InstanceAuditMACForKeys(keys, proof.keyID, proof.macVersion, proof.seq.Int64, proof.prev.String, fields)
			if macErr == nil && !hmac.Equal([]byte(expected), []byte(proof.hash.String)) {
				provenFailure = true
				if failedSeq == 0 || proof.seq.Int64 < failedSeq {
					failedSeq = proof.seq.Int64
				}
			}
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "instance audit: rows", err)
		return
	}
	if err := rows.Close(); err != nil {
		replyInternalError(w, h.logger, "close audit verification", err)
		return
	}
	if provenFailure {
		h.logger.Error("instance audit chain integrity failure; inspect audit history before explicit OWNER reseal")
		raiseAuditChainIncident(r.Context(), auditChainIncident{Kind: "chain_break", Scope: "instance", Seq: failedSeq, Reason: "instance audit row failed its MAC check while listing"})
	}
	writeJSON(w, http.StatusOK, out)
}

// AuditVerify walks the whole instance audit chain on demand: read-only, on
// the pool, never inside a writer transaction. Appends check only the tail,
// so this (with the backup drill) is where history is verified. The result
// carries historical_status, unchained_fallback and the first failure.
// GET /api/v1/admin/instance/audit/verify
func (h *InstanceAdminHandler) AuditVerify(w http.ResponseWriter, r *http.Request) {
	keys, err := journal.SigningKeysForContext(r.Context())
	if err != nil {
		replyInternalError(w, h.logger, "load audit verification keys", err)
		return
	}
	result, err := journal.VerifyInstanceAuditWithKeys(r.Context(), h.db, keys)
	if err != nil {
		replyInternalError(w, h.logger, "verify instance audit", err)
		return
	}
	if result.BrokenSeq > 0 {
		raiseAuditChainIncident(r.Context(), auditChainIncident{Kind: "chain_break", Scope: "instance", Seq: result.BrokenSeq, Reason: auditIncidentReason(result)})
	}
	writeJSON(w, http.StatusOK, result)
}

// ── helpers ─────────────────────────────────────────────────────────────────

func liveWorkspaceTx(ctx context.Context, tx *sql.Tx, wsID string) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspaces WHERE id = ? AND deleted_at IS NULL`, wsID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// lastOwnerTx reports whether userID is the only OWNER of the workspace.
func lastOwnerTx(ctx context.Context, tx *sql.Tx, wsID, userID string) (bool, error) {
	var others int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM workspace_members WHERE workspace_id = ? AND role = 'OWNER' AND user_id != ?`,
		wsID, userID).Scan(&others)
	return others == 0, err
}
