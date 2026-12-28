package api

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/database"
)

// guestAccountEndedReason is the suspension reason a Guest account carries
// once its last membership is gone. Only an instance administrator lifts it
// (Reactivate), which is the explicit step that turns a former Guest into an
// ordinary account.
const guestAccountEndedReason = "Guest access ended: the last workspace membership was removed"

// reasonGuestAccessEnded is the revoked_reason of the sessions it ends, so a
// forced logout of a former Guest is told apart from an administrator's.
const reasonGuestAccessEnded = "guest_access_ended"

// endGuestAccountTx runs inside a departure that removed a restricted (Guest)
// membership. A Guest is an outsider let into named resources and nothing
// else; the restriction is derived from their restricted membership rows, so
// once the last one is gone the account would otherwise become an ordinary
// one that can create workspaces and spend the instance's resources. When no
// membership of any kind remains, the account is suspended and every session
// (with its refresh token) and CLI token ends in the same transaction.
//
// A person who still holds another membership is left alone: a Guest in two
// workspaces stays a Guest in the other, and a person an administrator also
// trusted elsewhere keeps that trust.
func endGuestAccountTx(ctx context.Context, tx *sql.Tx, actorID, user string) (bool, error) {
	var remaining bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_members WHERE user_id=?)`, user).Scan(&remaining); err != nil {
		return false, err
	}
	if remaining {
		return false, nil
	}
	// The same floor as Suspend: the instance owner and the last active
	// instance administrator are never suspended. The membership still goes;
	// the skipped end is recorded so an administrator can act on it.
	// The owner is the account CREWSHIP_OWNER_EMAIL resolves to, compared
	// by id (isInstanceOwner), never by matching this row's address text.
	var instanceRole sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT instance_role FROM users WHERE id=?`, user).Scan(&instanceRole); err != nil {
		return false, err
	}
	owner, err := isInstanceOwner(ctx, tx, user)
	if err != nil {
		return false, err
	}
	protected := ""
	if owner {
		protected = "instance_owner"
	} else if instanceRole.String == "ADMIN" {
		last, err := lastActiveInstanceAdminTx(ctx, tx, user)
		if err != nil {
			return false, err
		}
		if last {
			protected = "last_instance_admin"
		}
	}
	if protected != "" {
		return false, auditInstance(withSecurityAuditFallback(ctx), nil, tx, "instance.guest_account_end_skipped", "user", user, "", map[string]any{
			"reason": guestAccountEndedReason, "protected": protected,
		})
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx, `UPDATE users SET suspended_at=?, suspended_reason=? WHERE id=? AND NOT `+database.OtherwiseSuspended, now, guestAccountEndedReason, user); err != nil {
		return false, err
	}
	if err := MarkAccessRevokedTx(ctx, tx, user); err != nil {
		return false, err
	}
	sessionsRevoked, err := tx.ExecContext(ctx, `UPDATE user_sessions SET revoked_at=?, revoked_reason=? WHERE user_id=? AND revoked_at IS NULL`, now, reasonGuestAccessEnded, user)
	if err != nil {
		return false, err
	}
	revoked, err := sessionsRevoked.RowsAffected()
	if err != nil {
		return false, err
	}
	// Ending access proceeds with a broken audit chain tail, as Suspend does.
	auditCtx := withSecurityAuditFallback(ctx)
	ids, err := revokeCLITokensAuditedTx(auditCtx, tx, actorID, user, now)
	if err != nil {
		return false, err
	}
	if err := auditInstance(auditCtx, nil, tx, "instance.user_suspended", "user", user, "", map[string]any{
		"reason": guestAccountEndedReason, "sessions_revoked": revoked, "cli_tokens_revoked": len(ids),
	}); err != nil {
		return false, err
	}
	if err := ackCLITokenRevocationsTx(ctx, tx, ids, user, now); err != nil {
		return false, err
	}
	return true, nil
}

// workspaceGuestsTx lists the Guests of a workspace, read before a delete
// cascade removes their membership rows.
func workspaceGuestsTx(ctx context.Context, tx *sql.Tx, workspaceID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT user_id FROM workspace_members WHERE workspace_id=? AND access_mode='restricted' ORDER BY user_id`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// endWorkspaceGuestsTx runs endGuestAccountTx, after a workspace delete
// cascade, for each Guest the workspace had, and returns the accounts it
// ended so the caller can disconnect them after the commit.
func endWorkspaceGuestsTx(ctx context.Context, tx *sql.Tx, actorID string, guests []string) ([]string, error) {
	var ended []string
	for _, user := range guests {
		done, err := endGuestAccountTx(ctx, tx, actorID, user)
		if err != nil {
			return nil, fmt.Errorf("end guest account: %w", err)
		}
		if done {
			ended = append(ended, user)
		}
	}
	return ended, nil
}

// announceGuestAccountEnded disconnects, after the commit, every live
// connection the ended account still holds: sockets, terminals and streams
// opened with a session or a CLI token. The credentials themselves were
// already revoked in the departure's transaction.
func announceGuestAccountEnded(store sessions.Store, streams *auth.StreamCredentials, user string) {
	if n, ok := store.(interface{ notifyUserRevoked(string) }); ok {
		n.notifyUserRevoked(user)
	}
	if streams != nil {
		streams.NotifyAccountRevoked(user)
	}
}

// notifyUserRevoked fans out a revocation of every session of userID that a
// caller committed in its own transaction, bypassing RevokeAllForUser.
func (s *notifyingSessionStore) notifyUserRevoked(userID string) {
	for _, n := range s.notifiers {
		n.NotifyUserRevoked(userID)
	}
}
