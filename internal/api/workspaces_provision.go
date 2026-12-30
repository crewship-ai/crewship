package api

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/emailidentity"
	"github.com/crewship-ai/crewship/internal/passwordstate"
)

// Provisioning a workspace member.
//
// The invite flow it replaces could not work on any instance without a mail
// server: CreateInvitation wrote a workspace_invitations row, never called
// the mailer (it holds none), and the token it returned never reached the
// UI. The invitee was told nothing and the admin had no link to pass on.
//
// One action instead: create the account if the email is new, put the person
// in the workspace, and hand the admin a setup link to deliver however they
// like — Slack, SMS, in person. When a mailer is eventually wired the same
// endpoint can also send it; the link stays as the fallback that always
// works.
//
// No password is chosen here, by anyone. The invitee sets their own through
// the reset-password page that already ships, which is why this needs no
// force-change-on-first-login machinery: there is nothing to force a change
// away from. An admin-chosen password would also live forever in whatever
// chat window it was pasted into.

// accountSetupTTL is how long a setup link stays valid.
//
// Deliberately far longer than resetTokenTTL (30 min). A reset is requested
// by someone sitting at the screen waiting for it; a setup link is sent by a
// third party who may write the message on Friday and be read on Monday. The
// two share a table and a redemption path but not a lifetime, which is what
// the separate `account_setup` purpose is for — a /forgot must not delete a
// pending setup token, and this must not loosen the reset window.
const accountSetupTTL = 7 * 24 * time.Hour

type provisionRequest struct {
	AccessMode string         `json:"access_mode"`
	Rights     []access.Right `json:"rights"`
	CreateOnly bool           `json:"create_only"` // Refuse existing accounts before membership/token mutations.
	Email      string         `json:"email"`
	Role       string         `json:"role"`
	FullName   string         `json:"full_name"`
	// ConfirmAdmin: see createInvitationRequest.
	ConfirmAdmin bool `json:"confirm_admin"`
}

type provisionResponse struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Role   string `json:"role"`
	// CreatedUser distinguishes "a new account exists" from "an existing
	// person joined this workspace". The UI says different things for each,
	// and only the first genuinely needs the setup link.
	CreatedUser bool   `json:"created_user"`
	SetupURL    string `json:"setup_url"`
	ExpiresAt   string `json:"expires_at"`
}

// provisionInvited answers somebody who does not administer the instance. It
// is the same whether the address has an account or not, and carries nothing
// that opens one.
type provisionInvited struct {
	Status       string `json:"status"`
	InvitationID string `json:"invitation_id"`
	Email        string `json:"email"`
	Role         string `json:"role"`
	ExpiresAt    string `json:"expires_at"`
	// See invitationResponse.
	Delivery string   `json:"delivery"`
	Contacts []string `json:"contacts,omitempty"`
}

// provisionableRoles mirrors the roles the membership API already accepts.
// OWNER is absent on purpose: transferring ownership is its own operation
// with its own consequences, not something to do while adding a colleague.
var provisionableRoles = map[string]bool{
	"ADMIN": true, "MANAGER": true, "MEMBER": true, "VIEWER": true,
}

// ProvisionMember creates (or reuses) an account and adds it to the
// workspace, returning a one-time setup link. Only for an instance
// administrator: a setup link chooses the password of an account, and the
// account opens every workspace it belongs to, now or later. From anybody
// else the request becomes an invitation, which the person has to accept.
// POST /api/v1/workspaces/{workspaceId}/members/provision
func (h *WorkspaceHandler) ProvisionMember(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if !canRole(RoleFromContext(r.Context()), "manage") {
		// Same tier as POST /members. A MANAGER may change someone's role
		// but must not mint accounts.
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	var req provisionRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	email := canonicalEmail(req.Email)
	if email == "" || !strings.Contains(email, "@") {
		replyError(w, http.StatusBadRequest, "a valid email is required")
		return
	}
	role := strings.ToUpper(strings.TrimSpace(req.Role))
	if role == "" {
		role = "MEMBER"
	}
	if !provisionableRoles[role] {
		replyError(w, http.StatusBadRequest, "role must be one of ADMIN, MANAGER, MEMBER, VIEWER")
		return
	}
	// Provisioning must follow the same ADMIN assignment boundary as
	// membership updates and invitations, before changing the target account.
	if role == "ADMIN" && RoleFromContext(r.Context()) != "OWNER" {
		replyError(w, http.StatusForbidden, "Only workspace owner can assign ADMIN role")
		return
	}

	if req.AccessMode == "" {
		req.AccessMode = "trusted"
	}
	if req.AccessMode != "trusted" && req.AccessMode != "restricted" || req.AccessMode == "trusted" && len(req.Rights) > 0 || req.AccessMode == "restricted" && role == "ADMIN" {
		replyError(w, 400, "Guest access requires a non-administrator role and explicit resource grants")
		return
	}
	if !isInstanceAdmin(r, h.db) {
		if req.CreateOnly {
			// Answering whether the address is new would tell them who has
			// an account on this instance.
			replyError(w, http.StatusForbidden, "Only an instance administrator can create an account")
			return
		}
		inv, ok := h.createInvitation(w, r, createInvitationRequest{
			Email: email, Role: role, AccessMode: req.AccessMode, Rights: req.Rights, ConfirmAdmin: req.ConfirmAdmin,
		})
		if !ok {
			return
		}
		writeJSON(w, http.StatusAccepted, provisionInvited{
			Status: inv.Status, InvitationID: inv.ID, Email: inv.Email, Role: inv.Role, ExpiresAt: inv.ExpiresAt,
			Delivery: inv.Delivery, Contacts: inv.Contacts,
		})
		return
	}
	origin := setupLinkOrigin(r)
	if origin == "" {
		replyError(w, http.StatusServiceUnavailable,
			"cannot determine this instance's URL; set CREWSHIP_PUBLIC_URL")
		return
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "provision: begin tx", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	actor := UserFromContext(r.Context())
	if actor == nil {
		replyError(w, 401, "Authentication required")
		return
	}
	if err := memberCreateActorIn(r.Context(), tx, actor.ID, workspaceID, role); err != nil {
		if errors.Is(err, access.ErrDenied) {
			replyError(w, 403, "Forbidden")
		} else {
			replyInternalError(w, h.logger, "authorize member provisioning", err)
		}
		return
	}

	createdUser := false
	// The shared address rule. An older account stored in other letters is
	// this person; the setup link below is then bound to its stored address,
	// which is what redeeming the token matches.
	var userID, storedEmail string
	res, err := resolveUserByEmail(r.Context(), tx, `SELECT id, email FROM users`, req.Email, &userID, &storedEmail)
	found, ambiguous := res == emailidentity.Found, res == emailidentity.Ambiguous
	if found {
		email = storedEmail
	}
	switch {
	case err != nil:
		replyInternalError(w, h.logger, "provision: lookup user", err)
		return
	case ambiguous:
		replyError(w, http.StatusConflict, "this email matches more than one existing account; an instance administrator must resolve them first")
		return
	case !found:
		userID = uuid.NewString()
		createdAt := time.Now().UTC().Format(time.RFC3339)
		// hashed_password stays NULL: the invitee sets it via the setup
		// link. email_verified stays NULL too — we cannot verify an address
		// we never mailed, and claiming otherwise would be a lie in the
		// audit trail.
		// NULL, not "": the UI falls back with `full_name ?? email`, and ??
		// does not fire on an empty string — storing "" rendered member rows
		// with no name AND no email, which is how this was found.
		var fullName any
		if n := strings.TrimSpace(req.FullName); n != "" {
			fullName = n
		}
		if _, err := tx.ExecContext(r.Context(),
			`INSERT INTO users (id, email, full_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
			userID, email, fullName, createdAt, createdAt); err != nil {
			replyInternalError(w, h.logger, "provision: insert user", err)
			return
		}
		createdUser = true
	}

	if err := administratorAccountEligible(r.Context(), tx, userID, role); err != nil {
		if errors.Is(err, errGuestAdministrator) {
			writeJSON(w, http.StatusConflict, invitationConflict(err))
		} else {
			replyInternalError(w, h.logger, "administrator eligibility", err)
		}
		return
	}
	if req.AccessMode == "restricted" {
		if err := guestAccountEligible(r.Context(), tx, userID); err != nil {
			if errors.Is(err, errGuestAdministrator) {
				writeJSON(w, http.StatusConflict, invitationConflict(err))
			} else {
				replyInternalError(w, h.logger, "Guest account eligibility", err)
			}
			return
		}
	}
	if req.CreateOnly && !createdUser {
		replyError(w, http.StatusConflict, "cannot provision a new account for this address")
		return
	}

	var already int
	if err := tx.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM workspace_members WHERE workspace_id = ? AND user_id = ?`,
		workspaceID, userID).Scan(&already); err != nil {
		replyInternalError(w, h.logger, "provision: membership check", err)
		return
	}
	if already > 0 {
		replyError(w, http.StatusConflict, "that person is already a member of this workspace")
		return
	}

	memberID := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339)
	// First, because ending a place changes the revision of a membership.
	if err := leaveGroupChatsTx(r.Context(), tx, workspaceID, userID); err != nil {
		replyInternalError(w, h.logger, "provision", err)
		return
	}
	if result, err := tx.ExecContext(r.Context(),
		`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		memberID, workspaceID, userID, role, now, now); err != nil {
		replyInternalError(w, h.logger, "provision: insert membership", err)
		return
	} else if n, err := result.RowsAffected(); err != nil || n != 1 {
		replyInternalError(w, h.logger, "acknowledge provision membership", errors.Join(err, errors.New("membership insert did not affect one row")))
		return
	}

	expected := access.Membership{ID: memberID, Mode: "trusted", Revision: 1}
	if req.AccessMode == "restricted" {
		expected, err = (access.Store{DB: h.db}).ReplaceIn(r.Context(), tx, UserFromContext(r.Context()).ID, userID, workspaceID, "restricted", access.Membership{ID: memberID, Revision: 1}, req.Rights)
		if err != nil {
			h.memberAccessError(w, err)
			return
		}
	}
	// A setup token sets a password. Minting one for an account SOMEBODY
	// ALREADY CONTROLS turns this endpoint into account takeover: creating a
	// workspace is self-serve (POST /api/v1/workspaces is authedSelfMut), so
	// any signed-up user could make themselves OWNER of a throwaway
	// workspace, provision a victim's email into it, and receive a live
	// token in the response — no mail is sent, so the victim never learns.
	// They would then redeem it at /auth/reset and own the account.
	//
	// An account with no password yet is different: nobody controls it, and
	// re-issuing is the legitimate "the link went astray" case.
	// "Has a password" is NOT the same question as "is controlled by
	// somebody", and the difference is a live takeover. A Google-only
	// account has hashed_password NULL forever (auth_google.go never sets
	// it) while being fully in use — so the first version of this check
	// happily minted a reset token for it. Google sign-in is now switched
	// off, but every deployment that ever had it enabled still holds
	// accounts of that shape, so the predicate has to cover them.
	//
	// Three signals, any one of which means hands off:
	//   · a password         — classic credential login
	//   · a linked OAuth row — someone signs in through a provider
	//   · a verified email   — the address was proven at some point
	// Only an account with none of them is genuinely unclaimed, which is
	// exactly what this endpoint creates and may legitimately re-issue for.
	claimed, err := accountClaimedTx(r.Context(), tx, userID)
	if err != nil {
		replyInternalError(w, h.logger, "provision: claimed check", err)
		return
	}
	if claimed && req.AccessMode == "restricted" {
		replyError(w, 409, "An existing account must accept a Guest invitation before account-wide restrictions apply")
		return
	}
	if claimed {
		notify, err := h.appendMemberCreatedIn(r.Context(), tx, actor.ID, workspaceID, userID, role, now, expected, memberCreationProvenance{CreatedUser: createdUser, SetupLinkIssued: false})
		if err != nil {
			replyInternalError(w, h.logger, "audit provisioned membership", err)
			return
		}
		if err := tx.Commit(); err != nil {
			replyInternalError(w, h.logger, "provision: commit", err)
			return
		}
		if notify != nil {
			notify()
		}
		h.logger.Info("workspace member added (existing account, no setup link issued)",
			"workspace_id", workspaceID, "email", email, "role", role,
			"by_user_id", UserFromContext(r.Context()).ID)
		writeJSON(w, http.StatusCreated, provisionResponse{
			UserID: userID, Email: email, Role: role, CreatedUser: false,
		})
		return
	}

	var suspended bool
	if err := tx.QueryRowContext(r.Context(), `SELECT suspended_at IS NOT NULL FROM users WHERE id=?`, userID).Scan(&suspended); err != nil {
		replyInternalError(w, h.logger, "provision: suspended check", err)
		return
	}
	if suspended {
		replyError(w, http.StatusConflict, "this account is suspended; an instance administrator must reactivate it first")
		return
	}
	rawToken, expires, err := issueSetupTokenTx(r.Context(), tx, email)
	if err != nil {
		replyInternalError(w, h.logger, "provision: setup token", err)
		return
	}

	notify, err := h.appendMemberCreatedIn(r.Context(), tx, actor.ID, workspaceID, userID, role, now, expected, memberCreationProvenance{CreatedUser: createdUser, SetupLinkIssued: true})
	if err != nil {
		replyInternalError(w, h.logger, "audit provisioned membership", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "provision: commit", err)
		return
	}
	if notify != nil {
		notify()
	}

	// Named actor, because minting an account for someone else is exactly
	// the kind of thing an audit reader needs attributed.
	h.logger.Info("workspace member provisioned",
		"workspace_id", workspaceID, "email", email, "role", role,
		"created_user", createdUser, "by_user_id", UserFromContext(r.Context()).ID)

	setupURL := setupLinkURL(origin, rawToken)

	writeJSON(w, http.StatusCreated, provisionResponse{
		UserID:      userID,
		Email:       email,
		Role:        role,
		CreatedUser: createdUser,
		SetupURL:    setupURL,
		ExpiresAt:   expires.Format(time.RFC3339),
	})
}

// accountClaimedTx reports whether somebody already controls the account, in
// which case no setup link may be minted for it (see ProvisionMember: minting
// one for a controlled account is account takeover). Any one of a password,
// a linked OAuth row or a verified email means hands off.
func accountClaimedTx(ctx context.Context, tx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, userID string) (bool, error) {
	var password, verified sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT hashed_password, email_verified FROM users WHERE id = ?`, userID).Scan(&password, &verified); err != nil {
		return false, err
	}
	var oauthLinks int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM accounts WHERE userId = ?`, userID).Scan(&oauthLinks); err != nil {
		return false, err
	}
	return passwordstate.Usable(password.String) ||
		oauthLinks > 0 ||
		(verified.Valid && verified.String != ""), nil
}

// issueSetupTokenTx mints a setup link token for an unclaimed account and
// returns the raw token (never stored) with its expiry. Any earlier setup
// token for the address is replaced, so re-issuing invalidates the link that
// went astray — scoped to its purpose so /forgot and this never clobber each
// other.
func issueSetupTokenTx(ctx context.Context, tx *sql.Tx, email string) (string, time.Time, error) {
	rawToken, err := generateResetToken()
	if err != nil {
		return "", time.Time{}, err
	}
	expires := time.Now().UTC().Add(accountSetupTTL)
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM verification_tokens WHERE identifier = ? AND purpose = 'account_setup'`, email); err != nil {
		return "", time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO verification_tokens (identifier, token, expires, purpose)
		 VALUES (?, ?, ?, 'account_setup')`,
		email, hashResetToken(rawToken), expires.Format(time.RFC3339)); err != nil {
		return "", time.Time{}, err
	}
	return rawToken, expires, nil
}

// setupLinkOrigin is only for links returned to the requesting admin.
// Emailed recovery links must never derive their host from a request.
// A proxy might terminate TLS even when the immediate peer is untrusted.
// Keep HTTPS unless this is an unambiguously direct local HTTP request.
func setupLinkOrigin(r *http.Request) string {
	configured := strings.TrimSpace(os.Getenv("CREWSHIP_PUBLIC_URL"))
	if configured != "" || r.TLS != nil || !directLocalSetupRequest(r) {
		return InstanceURLFromRequest(r, configured)
	}
	return expectedSelfOrigin(r)
}

func directLocalSetupRequest(r *http.Request) bool {
	matchingOrigin := false
	for key, values := range r.Header {
		name := strings.ToLower(key)
		if name == "forwarded" || strings.HasPrefix(name, "x-forwarded-") || name == "x-real-ip" || name == "via" {
			return false
		}
		if name == "origin" {
			if len(values) != 1 || !strings.EqualFold(values[0], "http://"+r.Host) {
				return false
			}
			matchingOrigin = true
		}
	}
	host := (&url.URL{Host: r.Host}).Hostname()
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip.IsLoopback() || (ip.IsPrivate() && matchingOrigin)
}

// setupLinkURL is the page an invitee opens to choose a password.
func setupLinkURL(origin, rawToken string) string {
	return origin + "/reset-password?token=" + url.QueryEscape(rawToken)
}
