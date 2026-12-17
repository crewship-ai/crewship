package api

import (
	"context"
	"database/sql"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// guestAccountEndedReason is the suspension reason a Guest account carries
// once its last membership is gone. Only an instance administrator lifts it
// (Reactivate), which is the explicit step that turns a former Guest into an
// ordinary account.
const guestAccountEndedReason = "Guest access ended: the last workspace membership was removed"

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
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx, `UPDATE users SET suspended_at=?, suspended_reason=? WHERE id=? AND suspended_at IS NULL`, now, guestAccountEndedReason, user); err != nil {
		return false, err
	}
	if err := MarkAccessRevokedTx(ctx, tx, user); err != nil {
		return false, err
	}
	sessionsRevoked, err := tx.ExecContext(ctx, `UPDATE user_sessions SET revoked_at=?, revoked_reason=? WHERE user_id=? AND revoked_at IS NULL`, now, reasonAdminRevoke, user)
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
