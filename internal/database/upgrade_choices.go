package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const preserveChoicesVersion = 20261225102642

// Each set is sparse. Membership means a saved cap of 3, no assignment
// (an explicitly disabled assignment already survives), or a disabled flag.
// Never copy audit data, skill configuration or credential material.
var upgradeChoices = []struct {
	version  int
	subjects string
}{
	{documentCapVersion, `SELECT workspace_id FROM workspace_artifact_creation_policy WHERE chat_run_create_limit=3`},
	{craftSkillVersion, `SELECT a.id FROM agents a WHERE a.deleted_at IS NULL AND NOT EXISTS (
 SELECT 1 FROM agent_skills h JOIN skills s ON s.id=h.skill_id WHERE h.agent_id=a.id
 AND s.vendor='crewship' AND s.source='BUNDLED' AND s.slug='crewship-craft')`},
	{craftToolsVersion, `SELECT id FROM feature_flags WHERE enabled=0 AND id='ff_'||key AND key IN (
 'craft_agent_tools_wordcraft','craft_agent_tools_gridcraft','craft_agent_tools_cadcraft',
 'craft_agent_tools_figcraft','craft_agent_tools_pdfcraft','craft_agent_tools_gridcraft_structural')`},
	{deckToolsVersion, `SELECT id FROM feature_flags WHERE enabled=0 AND id='ff_craft_agent_tools_deckcraft' AND key='craft_agent_tools_deckcraft'`},
	{dashboardVersion, `SELECT id FROM feature_flags WHERE enabled=0 AND id='ff_artifact_dashboard_data' AND key='artifact_dashboard_data'`},
	{agentAccessVersion, `SELECT id FROM feature_flags WHERE enabled=0 AND id='ff_artifact_agent_access_modes' AND key='artifact_agent_access_modes'`},
}

// captureUpgradeChoices runs after the normal snapshot and skew guard, before
// the first foreground migration. One commit covers every pending choice,
// including empty sets. A restart must never capture intermediate defaults.
func captureUpgradeChoices(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	applied, err := upgradeLedger(ctx, tx)
	if err != nil {
		return err
	}
	if applied[preserveChoicesVersion] || !applied[rc5Version] {
		return nil
	}
	// A fresh install can restart after creating seeded flags but before
	// applying their defaults. It has no customer choices yet.
	var provisioned bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspaces) OR EXISTS(SELECT 1 FROM users)`).Scan(&provisioned); err != nil {
		return err
	}
	if !provisioned {
		return nil
	}
	registered := false
	for _, m := range migrations {
		if m.version == preserveChoicesVersion && m.name == "preserve_rc5_choices" && !m.postDeploy {
			registered = true
		}
	}
	if !registered {
		return errors.New("missing foreground migration for saved upgrade choices")
	}
	// A marker distinguishes a completed empty capture from an unstarted one.
	for _, set := range upgradeChoices {
		if applied[set.version] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS _rc5_choices_v1 (
 version INTEGER NOT NULL, marker INTEGER NOT NULL, subject TEXT NOT NULL,
 PRIMARY KEY(version,marker,subject))`); err != nil {
			return err
		}
		var saved bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM _rc5_choices_v1 WHERE version=? AND marker=1)`, set.version).Scan(&saved); err != nil {
			return err
		}
		if saved {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO _rc5_choices_v1(version,marker,subject) SELECT ?,0,* FROM (`+set.subjects+`)`, set.version); err != nil {
			return fmt.Errorf("save choices for migration %d: %w", set.version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO _rc5_choices_v1 VALUES(?,1,'')`, set.version); err != nil {
			return err
		}
	}
	return tx.Commit()
}
