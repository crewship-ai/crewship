package api

import (
	"context"
	"database/sql"
	"errors"

	"github.com/crewship-ai/crewship/internal/backupplan"
	"github.com/crewship-ai/crewship/internal/inbox"
)

func (r *Router) demoBackupIncident(ctx context.Context, owner string) (string, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	ws := r.demoWorkspace
	user, err := demoInstanceRecipient(ctx, tx, ws, owner)
	if err != nil || user == "" {
		return "", false, err
	}
	var local bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_settings WHERE id=1 AND COALESCE(heartbeat_url,'')='' AND json_array_length(alert_channels)=0 AND json_extract(alert_events,'$.incomplete')=1)`).Scan(&local)
	if err != nil || !local {
		return "", false, err
	}
	inc, created, err := backupplan.CheckDemoBaseline(ctx, tx, ws, owner)
	if err != nil || inc == nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	if inc.State == "open" && len(inc.InboxItemIDs) == 0 {
		alerter := backupIncidentAlerter{db: r.db, logger: r.logger}
		alerter.deliverToAdmins(inbox.WithInternalDelivery(ctx), inc, "", []instanceAdminRef{{ID: user, WorkspaceID: ws}})
	}
	var id string
	err = r.db.QueryRowContext(ctx, `SELECT id FROM inbox_items WHERE workspace_id=? AND target_user_id=? AND kind='message' AND source_id=?`, ws, user, backupIncidentSource(inc.ID, user)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, created, err
}
