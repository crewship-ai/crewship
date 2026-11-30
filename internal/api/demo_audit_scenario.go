package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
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
	recipient, err := isolatedDemoAdmin(ctx, tx, ws, owner)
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

// Only the calling owner and the demo owner may administer this installation.
// Validate the demo user's current instance authority and workspace ownership
// before returning the single personal recipient for local delivery.
func isolatedDemoAdmin(ctx context.Context, tx *sql.Tx, workspace, owner string) (string, error) {
	var isolated bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM workspaces WHERE id<>? AND deleted_at IS NULL) AND NOT EXISTS(SELECT 1 FROM notification_channels WHERE enabled=1 AND deleted_at IS NULL) AND EXISTS(SELECT 1 FROM workspace_members WHERE workspace_id=? AND user_id=? AND role='OWNER')`, workspace, workspace, owner).Scan(&isolated); err != nil || !isolated {
		return "", err
	}
	rows, err := tx.QueryContext(ctx, `SELECT u.id,u.email,COALESCE(u.instance_role,''),COALESCE(m.role,'') FROM users u LEFT JOIN workspace_members m ON m.user_id=u.id AND m.workspace_id=? WHERE u.suspended_at IS NULL`, workspace)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var recipient string
	foundOwner := false
	for rows.Next() {
		var id, email, instanceRole, workspaceRole string
		if err := rows.Scan(&id, &email, &instanceRole, &workspaceRole); err != nil {
			return "", err
		}
		if instanceAdminSourceFor(email, instanceRole, false) == "" {
			continue
		}
		if strings.EqualFold(email, "demo@crewship.ai") && workspaceRole == "OWNER" {
			recipient = id
		} else if id != owner {
			return "", nil
		}
		if id == owner {
			foundOwner = true
		}
	}
	if err := rows.Err(); err != nil || !foundOwner {
		return "", err
	}
	return recipient, nil
}
