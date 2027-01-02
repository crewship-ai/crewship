package backupplan

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

// CheckDemoBaseline checks for the first successful local backup of the
// marked demo plan. The manual Retry on the resulting incident runs the plan
// normally. An already recovered incident stays recovered on every replay.
func CheckDemoBaseline(ctx context.Context, tx *sql.Tx, workspace, actor string) (*Incident, bool, error) {
	var count int
	var recipient Recipient
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(id,''),COALESCE(name,''),COALESCE(public_key,'') FROM backup_recipients WHERE name='Demo dispatch recovery' AND created_by=?`, actor).Scan(&count, &recipient.ID, &recipient.Name, &recipient.PublicKey)
	if err != nil || count != 1 {
		return nil, false, err
	}
	if err := NormalizeRecipient(&recipient); err != nil {
		return nil, false, err
	}
	p := Defaults(backup.PresetCustom)
	p.ID = "bp_demo_dispatch_v1_" + workspace
	p.Name = "Demo dispatch recovery baseline"
	p.Enabled = false
	p.WorkspaceIDs = []string{workspace}
	p.Contents = []string{backup.CategoryAgents}
	p.RecipientIDs = []string{recipient.ID}
	now := time.Now().UTC()
	if err := Normalize(ctx, &p, nil, nil); err != nil {
		return nil, false, err
	}
	var safe bool
	err = tx.QueryRowContext(ctx, `SELECT name=? AND created_by=? AND preset=? AND scope=? AND workspace_ids=json_array(?) AND contents=json_array(?) AND env_mode=? AND destinations=json_array('local') AND recipient_ids=json_array(?) AND enabled=0 FROM backup_plans WHERE id=?`, p.Name, actor, p.Preset, p.Scope, workspace, backup.CategoryAgents, p.EnvMode, recipient.ID, p.ID).Scan(&safe)
	if errors.Is(err, sql.ErrNoRows) {
		if err := InsertPlan(ctx, tx, &p, actor, now); err != nil {
			return nil, false, err
		}
	} else if err != nil || !safe {
		return nil, false, err
	}
	inc, err := scanIncident(tx.QueryRowContext(ctx, `SELECT `+incidentColumns+` FROM backup_incidents WHERE plan_id=? AND kind=? ORDER BY first_at,id LIMIT 1`, p.ID, IncidentIncomplete))
	if !errors.Is(err, ErrNotFound) {
		return inc, false, err
	}
	var started bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_runs WHERE plan_id=?)`, p.ID).Scan(&started); err != nil || started {
		return nil, false, err
	}
	return raiseIncident(ctx, tx, p.ID, IncidentIncomplete, "The demo plan has no recovery baseline yet. Run its first local encrypted backup to establish one.", "", now, false)
}
