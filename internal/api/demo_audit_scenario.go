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
	ok, err := isolatedDemoAdmin(ctx, tx, ws, owner)
	if err != nil || !ok {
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
	source := "audit_verified:" + receipt + ":" + owner
	item := inbox.Item{Kind: inbox.KindMessage, WorkspaceID: ws, SourceID: source, TargetUserID: owner, Title: "Workspace audit journal verified", BodyMD: "The journal passed its integrity check. Open the instance audit history to see the verification record.", SenderType: "system", SenderName: "Audit", Payload: map[string]any{"subkind": "audit_verification", "verification_id": receipt, "view_url": "/admin?tab=audit"}}
	if err := alerter.deliver(inbox.WithInternalDelivery(ctx), owner, receipt, item); err != nil {
		return "", false, err
	}
	var id string
	err = r.db.QueryRowContext(ctx, `SELECT id FROM inbox_items WHERE workspace_id=? AND kind='message' AND target_user_id=? AND source_id=?`, ws, owner, source).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, created, err
}

// The receipt is personal, and the scenario is unavailable when another
// workspace, another instance admin, or any enabled delivery channel exists.
func isolatedDemoAdmin(ctx context.Context, tx *sql.Tx, workspace, owner string) (bool, error) {
	var isolated bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM workspaces WHERE id<>? AND deleted_at IS NULL) AND NOT EXISTS(SELECT 1 FROM notification_channels WHERE enabled=1 AND deleted_at IS NULL) AND EXISTS(SELECT 1 FROM workspace_members WHERE workspace_id=? AND user_id=? AND role='OWNER')`, workspace, workspace, owner).Scan(&isolated); err != nil || !isolated {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,email,COALESCE(instance_role,'') FROM users WHERE suspended_at IS NULL`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var id, email, role string
		if err := rows.Scan(&id, &email, &role); err != nil {
			return false, err
		}
		if instanceAdminSourceFor(email, role, false) != "" {
			if id != owner {
				return false, nil
			}
			found = true
		}
	}
	return found, rows.Err()
}
