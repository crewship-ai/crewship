package database

import (
	"context"
	"database/sql"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

func upgradeInt(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestUpgradeChoicesRestart(t *testing.T) {
	db, path := upgradeFixture(t)
	ctx := t.Context()
	log := slog.New(slog.DiscardHandler)
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','w','w'),('no-policy','n','n');
 INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at,chat_run_create_limit) VALUES('w',1,1,'now',3);
 INSERT INTO agents(id,workspace_id,name,slug) VALUES('bare','w','bare','bare'),('disabled','w','disabled','disabled'),('existing','w','existing','existing');
 INSERT INTO skills(id,name,slug,display_name,source,vendor) VALUES('sk','crewship-craft','crewship-craft','Craft','BUNDLED','crewship');
 INSERT INTO agent_skills(id,agent_id,skill_id,enabled) VALUES('disabled-skill','disabled','sk',0),('existing-skill','existing','sk',1);
 INSERT INTO feature_flags(id,key,description,enabled,percentage) VALUES('ff_craft_agent_tools_wordcraft','craft_agent_tools_wordcraft','test',0,100),
 ('ff_craft_agent_tools_deckcraft','craft_agent_tools_deckcraft','test',0,100);
 UPDATE feature_flags SET enabled=0,updated_at=created_at WHERE key IN ('artifact_agent_access_modes','artifact_dashboard_data','artifact_interactive');
 INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('override','ff_craft_agent_tools_wordcraft','w',1)`)
	if err := captureUpgradeChoices(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	if upgradeInt(t, db.DB, "SELECT count(*) FROM _rc5_choices_v1 WHERE marker=1") != 6 {
		t.Fatal("missing markers")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Simulate process loss immediately after capture and then after the
	// historical migrations committed. Both restarts must keep original sets.
	if err := captureUpgradeChoices(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	if err := MigrateBefore(ctx, db.DB, log, "preserve_rc5_choices"); err != nil {
		t.Fatal(err)
	}
	if upgradeInt(t, db.DB, "SELECT count(*) FROM agent_skills WHERE agent_id='bare'") != 1 {
		t.Fatal("fixture did not exercise historical backfill")
	}
	// Fail after restoring the cap, before committing C.
	mustExec(t, db.DB, `CREATE TRIGGER stop_preservation BEFORE UPDATE OF enabled ON feature_flags
 WHEN NEW.enabled=0 BEGIN SELECT raise(ABORT,'interrupted'); END`)
	if err := Migrate(ctx, db.DB, log); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("missing interruption: %v", err)
	}
	for _, q := range []string{"SELECT count(*) FROM agent_skills WHERE agent_id='bare'", "SELECT count(*) FROM workspace_artifact_creation_policy WHERE chat_run_create_cap IS NULL", "SELECT count(*) FROM sqlite_master WHERE name='_rc5_choices_v1'"} {
		if upgradeInt(t, db.DB, q) != 1 {
			t.Fatalf("rollback: %s", q)
		}
	}
	mustExec(t, db.DB, "DROP TRIGGER stop_preservation")
	var first UpgradeReport
	for i := range 2 {
		if err := Migrate(ctx, db.DB, log); err != nil {
			t.Fatal(err)
		}
		for q, want := range map[string]int{
			"SELECT count(*) FROM agent_skills WHERE agent_id='bare'":                                                                                                                             1,
			"SELECT count(*) FROM agent_skills WHERE agent_id='disabled' AND enabled=0 OR agent_id='existing' AND enabled=1":                                                                      2,
			"SELECT count(*) FROM workspace_artifact_creation_policy":                                                                                                                             1,
			"SELECT chat_run_create_cap FROM workspace_artifact_creation_policy WHERE workspace_id='w'":                                                                                           3,
			"SELECT count(*) FROM feature_flags WHERE key IN ('craft_agent_tools_wordcraft','craft_agent_tools_deckcraft','artifact_agent_access_modes','artifact_dashboard_data') AND enabled=0": 4,
			"SELECT enabled FROM feature_flag_overrides WHERE id='override'":                                                                                                                      1,
			"SELECT count(*) FROM sqlite_master WHERE name='_rc5_choices_v1'":                                                                                                                     0,
			"SELECT sum(preserved) FROM rc5_upgrade_report":                                                                                                                                       5,
			"SELECT sum(changed) FROM rc5_upgrade_report":                                                                                                                                         1,
		} {
			if n := upgradeInt(t, db.DB, q); n != want {
				t.Errorf("%s = %d, want %d", q, n, want)
			}
		}
		cancelCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := ReadUpgradeReport(cancelCtx, db.DB); err == nil {
			t.Fatal("canceled read succeeded")
		}
		report, err := ReadUpgradeReport(ctx, db.DB)
		if err != nil || len(report.Choices) != 6 || len(report.Current) != 1 || report.Current[0].Code != "unsaved_document_limit" {
			t.Fatalf("report: %+v %v", report, err)
		}
		if i == 0 {
			first = report
		} else if !reflect.DeepEqual(first, report) {
			t.Fatal("restart changed report")
		}
	}
	fresh := openMigratedTestSQL(t)
	schema := func(db *sql.DB) string {
		var s string
		if err := db.QueryRow("SELECT group_concat(sql,char(10) ORDER BY type,name) FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if schema(fresh) != schema(db.DB) {
		t.Fatal("upgraded schema differs from fresh install")
	}
}

func TestUpgradeChoicesMissingEvidence(t *testing.T) {
	db, _ := upgradeFixture(t)
	ctx := t.Context()
	log := slog.New(slog.DiscardHandler)
	if err := captureUpgradeChoices(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	if upgradeInt(t, db.DB, "SELECT count(*) FROM sqlite_master WHERE name='_rc5_choices_v1'") != 0 {
		t.Fatal("interrupted fresh installation saved defaults")
	}
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','w','w');
 INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at,chat_run_create_limit) VALUES('w',1,1,'now',3)`)
	if err := MigrateBefore(ctx, db.DB, log, "preserve_rc5_choices"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db.DB, log); err != nil {
		t.Fatal(err)
	}
	if upgradeInt(t, db.DB, "SELECT count(*) FROM rc5_upgrade_report") != 0 || upgradeInt(t, db.DB, "SELECT count(*) FROM workspace_artifact_creation_policy WHERE chat_run_create_cap IS NULL") != 1 {
		t.Fatal("inferred a choice on an already migrated nightly")
	}
}

func TestUpgradeChoicesCaptureFailure(t *testing.T) {
	db, _ := upgradeFixture(t)
	ctx := t.Context()
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','w','w'); ALTER TABLE agent_skills RENAME TO missing_skills`)
	if err := Migrate(ctx, db.DB, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "capture pre-upgrade choices") {
		t.Fatalf("capture failure: %v", err)
	}
	if upgradeInt(t, db.DB, "SELECT count(*) FROM sqlite_master WHERE name='_rc5_choices_v1'") != 0 || upgradeInt(t, db.DB, "SELECT max(version) FROM _migrations") != rc5Version {
		t.Fatal("partial capture or migration committed")
	}
	mustExec(t, db.DB, `UPDATE _migrations SET name='different' WHERE version=20261210161005`)
	if err := captureUpgradeChoices(ctx, db.DB); err == nil || !strings.Contains(err.Error(), "ledger") {
		t.Fatalf("ledger mismatch: %v", err)
	}
}

func TestUpgradeChoicesPartialNightly(t *testing.T) {
	db, _ := upgradeFixture(t)
	ctx := t.Context()
	log := slog.New(slog.DiscardHandler)
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','w','w');
 INSERT INTO agents(id,workspace_id,name,slug) VALUES('bare','w','bare','bare');
 INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at,chat_run_create_limit) VALUES('w',1,1,'now',3)`)
	if err := MigrateBefore(ctx, db.DB, log, "craft_skill_for_existing_agents"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db.DB, "UPDATE agents SET schedule_set_config_sha256='prior',webhook_secret_set_config_sha256='previous' WHERE id='bare'")
	if err := Migrate(ctx, db.DB, log); err != nil {
		t.Fatal(err)
	}
	if upgradeInt(t, db.DB, "SELECT count(*) FROM agents WHERE id='bare' AND schedule_set_config_sha256='prior' AND webhook_secret_set_config_sha256='previous'") != 1 {
		t.Fatal("automations confirmed on behalf of a user")
	}
	report, err := ReadUpgradeReport(ctx, db.DB)
	if err != nil || len(report.Choices) != 1 || report.Choices[0].Code != "craft_skill" || report.Choices[0].Changed != 1 || !strings.Contains(report.Choices[0].Action, "confirmation") {
		t.Fatalf("report: %+v %v", report, err)
	}
	if upgradeInt(t, db.DB, "SELECT count(*) FROM workspace_artifact_creation_policy WHERE chat_run_create_cap IS NULL") != 1 || upgradeInt(t, db.DB, "SELECT count(*) FROM agent_skills WHERE agent_id='bare'") != 1 {
		t.Fatal("applied migration was guessed or pending choice was lost")
	}
}

func TestUpgradeReportNoGuessedHistory(t *testing.T) {
	db := openMigratedTestSQL(t)
	mustExec(t, db, `INSERT INTO workspaces(id,name,slug) VALUES('w','w','w')`)
	report, err := ReadUpgradeReport(t.Context(), db)
	if err != nil || len(report.Choices) != 0 || len(report.Current) != 1 || strings.Contains(report.Current[0].Action, "from 3") || !strings.Contains(report.Current[0].Action, "25") {
		t.Fatalf("fresh install attributed an upgrade: %+v %v", report, err)
	}
}

func TestUpgradeChoicesSnapshotRollback(t *testing.T) {
	db, path := upgradeFixture(t)
	ctx := t.Context()
	log := slog.New(slog.DiscardHandler)
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','w','w');
 INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at,chat_run_create_limit) VALUES('w',1,1,'now',3)`)
	t.Setenv("CREWSHIP_SKIP_MIGRATION_BACKUP", "")
	if err := SnapshotBeforeMigrate(ctx, db, log); err != nil {
		t.Fatal(err)
	}
	snaps, err := ListSnapshots(path)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshot: %v %v", snaps, err)
	}
	if err := Migrate(ctx, db.DB, log); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db.DB, "UPDATE workspace_artifact_creation_policy SET chat_run_create_cap=12")
	if err := Migrate(ctx, db.DB, log); err != nil {
		t.Fatal(err)
	}
	if upgradeInt(t, db.DB, "SELECT chat_run_create_cap FROM workspace_artifact_creation_policy") != 12 {
		t.Fatal("restart undid manual edit")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSnapshot(path, snaps[0].Path); err != nil {
		t.Fatal(err)
	}
	restored, err := Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if upgradeInt(t, restored.DB, "SELECT max(version) FROM _migrations") != rc5Version || upgradeInt(t, restored.DB, "SELECT count(*) FROM sqlite_master WHERE name IN ('_rc5_choices_v1','rc5_upgrade_report')") != 0 || upgradeInt(t, restored.DB, "SELECT chat_run_create_limit FROM workspace_artifact_creation_policy") != 3 {
		t.Fatal("snapshot retained upgrade state")
	}
}
