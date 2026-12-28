package api

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/mailer"
)

// How an invited person gets in. The code of an invitation is proof that its
// holder reads the invited mailbox, so it leaves the server in that mail and
// nowhere else: not in an answer, not in a log, not in the journal. Without
// mail an instance administrator checks the person instead.
const (
	invitationByEmail         = "email"
	invitationByAdministrator = "administrator"

	invitationRevokedByUpgrade = "revoked:upgrade:"
)

// invitationLinkBase is where links in invitation mails point, or nil when no
// mail can be sent. The origin is never taken from a request.
func (h *WorkspaceHandler) invitationLinkBase() *url.URL {
	if h.mail == nil || !h.mail.Configured() {
		return nil
	}
	raw := strings.TrimSpace(os.Getenv("CREWSHIP_PUBLIC_URL"))
	if raw == "" {
		return nil
	}
	base, err := parsePublicBase(raw)
	if err != nil {
		return nil
	}
	return base
}

// deliverInvitation tells how the person gets in and, with mail, sends the
// code after the caller has answered. A mail that fails leaves the invitation
// for an instance administrator to approve.
func (h *WorkspaceHandler) deliverInvitation(ctx context.Context, inv *invitationResponse, code string) {
	inv.Delivery = invitationByAdministrator
	base := h.invitationLinkBase()
	if base == nil {
		inv.Contacts = h.invitationContacts(ctx)
		return
	}
	inv.Delivery = invitationByEmail
	var workspace string
	if err := h.db.QueryRowContext(ctx, `SELECT name FROM workspaces WHERE id=?`, inv.WorkspaceID).Scan(&workspace); err != nil {
		workspace = "a workspace"
	}
	link := *base
	link.Path = "/join"
	link.Fragment = "invitation_token=" + code
	message := invitationMail(inv.Email, workspace, inv.Role, link.String())
	id := inv.ID
	sendCtx := context.WithoutCancel(ctx)
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		sendCtx, cancel := context.WithTimeout(sendCtx, accountMailSendTimeout)
		defer cancel()
		if err := h.mail.Send(sendCtx, message); err != nil {
			h.logger.Error("invitation mail failed; an instance administrator can approve the invitation", "invitation_id", id, "error", err)
		}
	}()
}

// invitationContacts names who can approve an invitation, for the person who
// has to ask them.
func (h *WorkspaceHandler) invitationContacts(ctx context.Context) []string {
	admins, err := listInstanceAdmins(ctx, h.db)
	if err != nil {
		h.logger.Warn("invitation: list instance administrators", "error", err)
		return nil
	}
	out := []string{}
	for _, a := range admins {
		if len(out) == 3 {
			break
		}
		if a.Name != "" {
			out = append(out, a.Name+" ("+a.Email+")")
		} else {
			out = append(out, a.Email)
		}
	}
	return out
}

func roleMeaning(role string) string {
	switch role {
	case "ADMIN":
		return "Admin: manages people, crews, credentials and settings of the workspace"
	case "MANAGER":
		return "Manager: runs crews and routines and looks after the work of others"
	case "VIEWER":
		return "Viewer: reads what is shared, changes nothing"
	default:
		return "Member: works with crews and shared content"
	}
}

func invitationMail(to, workspace, role, link string) mailer.Message {
	return mailer.Message{
		To:      to,
		Subject: "You are invited to a Crewship workspace",
		Text: fmt.Sprintf(`You are invited to the workspace "%s".

Your role would be %s.

Open this link within 7 days, sign in with this address and accept:

%s

If you do not have an account yet, ask the person who invited you. If you did not expect this, ignore the message. Nothing happens until you accept.`, workspace, roleMeaning(role), link),
		HTML: fmt.Sprintf(`<!doctype html>
<html><body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;max-width:560px;margin:0 auto;padding:32px;color:#18181b;">
<h2 style="margin:0 0 16px 0;font-size:20px;">You are invited to %s</h2>
<p>Your role would be <strong>%s</strong>.</p>
<p>Open the invitation within 7 days, sign in with this address and accept.</p>
<p style="margin:24px 0;"><a href="%s" style="display:inline-block;background:#2563eb;color:#fff;padding:12px 20px;border-radius:6px;text-decoration:none;font-weight:600;">Open the invitation</a></p>
<p style="color:#71717a;font-size:13px;">If you do not have an account yet, ask the person who invited you. If you did not expect this, ignore the message. Nothing happens until you accept.</p>
</body></html>`, html.EscapeString(workspace), html.EscapeString(roleMeaning(role)), html.EscapeString(link)),
	}
}

// openInvitationWhere selects the invitations this account may accept without
// a mailed code: those for its own address that an instance administrator has
// approved, or any for an address that a sign-in provider confirmed. Everything else is sql.ErrNoRows, so the answer never tells an
// invitation that exists from one that does not.
const openInvitationFrom = ` FROM workspace_invitations i
	JOIN workspaces w ON w.id=i.workspace_id AND w.deleted_at IS NULL
	JOIN users u ON u.id=? AND u.suspended_at IS NULL AND LOWER(u.email)=LOWER(i.email)
`
const openInvitationWhere = openInvitationFrom + `	WHERE i.accepted_at IS NULL AND i.token NOT LIKE 'revoked:%'
	AND julianday(i.expires_at)>julianday('now')
	AND (i.approved_at IS NOT NULL OR COALESCE(u.email_verified,'')!='')`

// openInvitationProof also finds one the same person has accepted already, so
// that a repeated request gets the same answer.
func openInvitationProof(ctx context.Context, tx *sql.Tx, userID, invitationID string) (proof string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT i.token`+openInvitationWhere+` AND i.id=?`, userID, invitationID).Scan(&proof)
	if err == sql.ErrNoRows {
		err = tx.QueryRowContext(ctx, `SELECT i.token`+openInvitationFrom+` WHERE i.accepted_at IS NOT NULL AND i.token NOT LIKE 'revoked:%' AND i.id=?
			AND EXISTS(SELECT 1 FROM workspace_members m WHERE m.workspace_id=i.workspace_id AND m.user_id=u.id)`, userID, invitationID).Scan(&proof)
	}
	return proof, err
}

type openInvitation struct {
	ID            string `json:"id"`
	WorkspaceName string `json:"workspace_name"`
	Role          string `json:"role"`
	RoleMeaning   string `json:"role_meaning"`
	Guest         bool   `json:"guest"`
	ExpiresAt     string `json:"expires_at"`
}

func openInvitations(ctx context.Context, db *sql.DB, userID string) ([]openInvitation, error) {
	rows, err := db.QueryContext(ctx, `SELECT i.id, w.name, i.role, i.access_mode='restricted', i.expires_at`+openInvitationWhere+` ORDER BY i.created_at DESC, i.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []openInvitation{}
	for rows.Next() {
		var inv openInvitation
		if err := rows.Scan(&inv.ID, &inv.WorkspaceName, &inv.Role, &inv.Guest, &inv.ExpiresAt); err != nil {
			return nil, err
		}
		inv.RoleMeaning = roleMeaning(inv.Role)
		out = append(out, inv)
	}
	return out, rows.Err()
}

// invitationTTL is how long an invitation stays open.
const invitationTTL = 7 * 24 * time.Hour
