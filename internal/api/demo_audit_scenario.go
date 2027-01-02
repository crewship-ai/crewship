package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Verify the selected workspace's real journal and retain its successful
// check as an instance audit event. The personal delivery can resume from
// that event after a restart, without resealing or rewriting audit history.
func (r *Router) verifyDemoJournal(ctx context.Context, owner string) (string, bool, error) {
	ws := r.demoWorkspace
	key := "demo-journal-v1:" + ws
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	recipient, err := demoInstanceRecipient(ctx, tx, ws, owner)
	if err != nil || recipient == "" {
		return "", false, err
	}
	var receipt string
	err = tx.QueryRowContext(ctx, `SELECT id FROM instance_audit_logs WHERE action='audit.workspace_verified' AND entity_id=? AND target_workspace_id=? AND user_id=?`, key, ws, owner).Scan(&receipt)
	created := errors.Is(err, sql.ErrNoRows)
	if created {
		keys, err := journal.SigningKeysForContext(ctx)
		if err != nil {
			return "", false, err
		}
		result, err := journal.VerifyChainWithKeys(ctx, tx, ws, keys)
		if err != nil || !result.OK || result.Count == 0 {
			return "", false, err
		}
		receipt = generateCUID()
		fields := journal.InstanceAuditFields{ID: receipt, Action: "audit.workspace_verified", EntityType: "audit_chain", EntityID: sql.NullString{String: key, Valid: true}, UserID: sql.NullString{String: owner, Valid: true}, TargetWorkspaceID: sql.NullString{String: ws, Valid: true}, Metadata: sql.NullString{String: fmt.Sprintf(`{"verified_entries":%d}`, result.Count), Valid: true}, CreatedAt: tsformat.Format(time.Now())}
		if err := appendInstanceAuditTxMode(ctx, tx, fields, false); err != nil {
			return "", false, err
		}
	} else if err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	alerter := auditChainAlerter{db: r.db, logger: r.logger}
	source := "audit_verified:" + receipt + ":" + recipient
	item := inbox.Item{Kind: inbox.KindMessage, WorkspaceID: ws, SourceID: source, TargetUserID: recipient, Title: "Workspace audit journal verified", BodyMD: "The journal passed its integrity check. Open the instance audit history to see the verification record.", SenderType: "system", SenderName: "Audit", Payload: map[string]any{"subkind": "audit_verification", "verification_id": receipt, "view_url": "/admin?tab=audit"}}
	if err := alerter.deliver(inbox.WithInternalDelivery(ctx), recipient, receipt, item); err != nil {
		return "", false, err
	}
	var id string
	err = r.db.QueryRowContext(ctx, `SELECT id FROM inbox_items WHERE workspace_id=? AND kind='message' AND target_user_id=? AND source_id=?`, ws, recipient, source).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, created, err
}

// demoInstanceRecipient returns the only account an instance-level demo
// scenario may deliver to: demo@crewship.ai, an unsuspended instance
// administrator who owns the pinned demo workspace. The scenario route only
// exists in the development opt-in, and every delivery is personal and kept
// out of external channels, so other administrators, other workspaces and
// configured notification channels never see the demo item.
func demoInstanceRecipient(ctx context.Context, tx *sql.Tx, workspace, owner string) (string, error) {
	var callerOwns bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_members WHERE workspace_id=? AND user_id=? AND role='OWNER')`, workspace, owner).Scan(&callerOwns); err != nil || !callerOwns {
		return "", err
	}
	var id, instanceRole string
	err := tx.QueryRowContext(ctx, `SELECT u.id,COALESCE(u.instance_role,'') FROM users u JOIN workspace_members m ON m.user_id=u.id AND m.workspace_id=? AND m.role='OWNER' WHERE u.suspended_at IS NULL AND lower(u.email)='demo@crewship.ai'`, workspace).Scan(&id, &instanceRole)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	ownerID, err := instanceOwnerID(ctx, tx)
	if err != nil || instanceAdminSourceFor(ownerID, id, instanceRole, false) == "" {
		return "", err
	}
	return id, nil
}
