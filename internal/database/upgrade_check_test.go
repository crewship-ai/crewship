package database

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func upgradeFixture(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.db")
	if err := copyTemplateFile(rc5TemplatePath(t), path); err != nil {
		t.Fatal(err)
	}
	db, err := Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

// The empty database of the released version is built once. Every test has a
// copy of its own and runs the upgrade itself on it.
var rc5Template struct {
	sync.Mutex
	path string
}

func rc5TemplatePath(t *testing.T) string {
	t.Helper()
	rc5Template.Lock()
	defer rc5Template.Unlock()
	if rc5Template.path != "" {
		return rc5Template.path
	}
	db, err := Open("file:"+filepath.Join(t.TempDir(), "work.db"), WithSynchronous(SynchronousNormal))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := applyMigrationsUpTo(t.Context(), db.DB, rc5Version, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(templateDir, "rc5.db")
	if _, err := db.ExecContext(t.Context(), "VACUUM INTO ?", out); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(out, 0o400); err != nil {
		t.Fatal(err)
	}
	rc5Template.path = out
	return out
}

func TestUpgradeCheckSource(t *testing.T) {
	db, path := upgradeFixture(t)
	ctx := t.Context()
	_, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('w','w','w'),('unsaved','unsaved','unsaved');
 INSERT INTO agents(id,workspace_id,name,slug,schedule_enabled,webhook_secret) VALUES('private-id','w','private-name','agent',1,'private-token');
 INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at,chat_run_create_limit) VALUES('w',1,1,'now',3);
 INSERT INTO users(id,email,full_name) VALUES('one','private-email@example.org','one'),('two','Private-email@example.org','two');`)
	if err != nil {
		t.Fatal(err)
	}
	report := CheckUpgrade(ctx, db.DB, path)
	if !report.Complete || report.Blocked || report.DatabaseBytes == 0 {
		t.Fatalf("%+v", report)
	}
	counts := map[string]int64{}
	for _, f := range report.Findings {
		counts[f.Code] = f.Count
	}
	for _, code := range []string{"agent_schedules", "agent_webhooks", "document_limit", "unsaved_document_limit", "email_collisions", "craft_candidates"} {
		if counts[code] != 1 {
			t.Errorf("%s: %+v", code, report)
		}
	}
	data, err := json.Marshal(report)
	if err != nil || strings.Contains(strings.ToLower(string(data)), "private-") {
		t.Fatal("sensitive output")
	}
	var maxVersion int
	if err := db.QueryRow("SELECT max(version) FROM _migrations").Scan(&maxVersion); err != nil || maxVersion != rc5Version {
		t.Fatalf("ledger changed: %d %v", maxVersion, err)
	}
}

func TestUpgradeCheckConflicts(t *testing.T) {
	for _, tc := range []struct{ name, setup string }{
		{"workbook_check", `DROP TABLE craft_native_proposals; CREATE TABLE craft_native_proposals(content BLOB CHECK (length(content) BETWEEN 1 AND 33554432))`},
		{"shared_document_links", `PRAGMA foreign_keys=OFF;
 INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application,state) VALUES('p','w','c',hex(zeroblob(32)),'gridcraft','ready'); PRAGMA foreign_keys=ON`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, path := upgradeFixture(t)
			if _, err := db.Exec(tc.setup); err != nil {
				t.Fatal(err)
			}
			report := CheckUpgrade(t.Context(), db.DB, path+".missing")
			if report.Complete || !report.Blocked {
				t.Fatalf("incomplete storage check masked conflict: %+v", report)
			}
			if err := Migrate(t.Context(), db.DB, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "upgrade conflict") {
				t.Fatalf("unexpected migration result: %v", err)
			}
			var maxVersion int
			if err := db.QueryRow("SELECT max(version) FROM _migrations").Scan(&maxVersion); err != nil || maxVersion != rc5Version {
				t.Fatalf("ledger changed: %d %v", maxVersion, err)
			}
		})
	}
}

func TestUpgradeCheckOnlyPendingChanges(t *testing.T) {
	db, path := upgradeFixture(t)
	ctx := t.Context()
	mustExec(t, db.DB, `INSERT INTO users(id,email,hashed_password,instance_role) VALUES('admin','admin@example.test','h','ADMIN')`)
	// Existing imported settings can match the seed exactly. Overrides must stay separate.
	mustExec(t, db.DB, `INSERT INTO feature_flags(id,key,description,enabled,percentage,created_at,updated_at)
 VALUES('ff_craft_agent_tools_deckcraft','craft_agent_tools_deckcraft','example',0,100,'then','then'),
 ('ff_craft_agent_tools_wordcraft','craft_agent_tools_wordcraft','example',0,100,'then','then')`)
	mustExec(t, db.DB, `PRAGMA foreign_keys=OFF;
 INSERT INTO credential_crews(credential_id,crew_id) VALUES('private-credential','missing');
 PRAGMA foreign_keys=ON`)
	r := CheckUpgrade(ctx, db.DB, path)
	if !r.Complete || r.Blocked {
		t.Fatalf("unrelated broken link blocked the upgrade: %+v", r)
	}
	seen := map[string]bool{}
	for _, f := range r.Findings {
		seen[f.Code] = true
	}
	for _, code := range []string{"craft_tools", "deck_tools", "invalid_credential_links"} {
		if !seen[code] {
			t.Errorf("missing %s: %+v", code, r)
		}
	}
	if err := Migrate(ctx, db.DB, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	r = CheckUpgrade(ctx, db.DB, path)
	if r.Blocked || !r.Complete || len(r.Findings) != 2 || r.Findings[0].Code != "journal_rows" || r.Findings[1].Code != "journal_bytes" {
		t.Fatalf("checked changes already applied: %+v", r)
	}
}

func TestUpgradeCheckIntermediateNightly(t *testing.T) {
	db, path := upgradeFixture(t)
	ctx := t.Context()
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w','w','w');
 INSERT INTO users(id,email) VALUES('u','case@example.test'),('u2','Case@example.test');
 INSERT INTO agents(id,workspace_id,name,slug,schedule_enabled,webhook_secret) VALUES('a','w','one','one',1,'opaque');
 INSERT INTO agents(id,workspace_id,name,slug) VALUES('off','w','off','off'),('removed','w','removed','removed');
 INSERT INTO skills(id,name,slug,display_name,source,vendor) VALUES('sk','crewship-craft','crewship-craft','Craft','BUNDLED','crewship');
 INSERT INTO agent_skills(id,agent_id,skill_id,enabled) VALUES('off','off','sk',0);
 INSERT INTO journal_entries(id,workspace_id,agent_id,entry_type,actor_type,summary,payload) VALUES('removed','w','removed','skill.unassigned','user','s','{"skill_id":"sk"}');
 INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p','w','p','p','{}','h');
 INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('ps','w','s','p','0 9 * * *');
 INSERT INTO journal_entries(id,workspace_id,agent_id,entry_type,actor_type,summary,payload) VALUES('j','w','a','skill.unassigned','user','s','not json');
 INSERT INTO feature_flags(id,key,description,enabled,percentage) VALUES('ff_craft_agent_tools_wordcraft','craft_agent_tools_wordcraft','test',0,100)`)
	read := func() map[string]int64 {
		t.Helper()
		report := CheckUpgrade(ctx, db.DB, path)
		if !report.Complete || report.Blocked {
			t.Fatalf("%+v", report)
		}
		counts := map[string]int64{}
		for _, f := range report.Findings {
			counts[f.Code] = f.Count
			if f.Code == "craft_candidates" && (!strings.Contains(f.Action, "unassign") || !strings.Contains(f.Action, "confirm") || !strings.Contains(f.Action, "unknown")) {
				t.Errorf("missing Craft guidance: %s", f.Action)
			}
		}
		return counts
	}
	before := read()
	for code, want := range map[string]int64{"new_craft_tools": 4, "new_grid_structural": 1, "new_deck_tools": 1, "craft_tools": 1, "craft_candidates": 1, "journal_rows": 2} {
		if before[code] != want {
			t.Errorf("%s=%d, want %d", code, before[code], want)
		}
	}
	if before["journal_bytes"] <= 0 {
		t.Error("missing journal size")
	}
	if err := MigrateBefore(ctx, db.DB, slog.New(slog.DiscardHandler), "craft_skill_for_existing_agents"); err != nil {
		t.Fatal(err)
	}
	after := read()
	for _, code := range []string{"email_collisions", "unconfirmed_agent_schedules", "unconfirmed_routine_schedules", "unconfirmed_agent_webhooks"} {
		if after[code] != 1 {
			t.Errorf("missing current %s", code)
		}
	}
	mustExec(t, db.DB, `UPDATE agents SET webhook_secret_set_by_user_id='u',schedule_set_by_user_id='u'; UPDATE pipeline_schedules SET creator_setup_sha256='saved'; DELETE FROM users WHERE id='u2'`)
	for code := range read() {
		if strings.HasPrefix(code, "unconfirmed_") || code == "email_collisions" || strings.HasPrefix(code, "new_") {
			t.Errorf("stale %s", code)
		}
	}
}

func TestUpgradeWarnsWithoutNewSuspensions(t *testing.T) {
	t.Setenv("CREWSHIP_OWNER_EMAIL", "")
	db, path := upgradeFixture(t)
	mustExec(t, db.DB, `INSERT INTO users(id,email,hashed_password,instance_role,suspended_at)
		VALUES('admin','admin@example.test','h','ADMIN','2026-12-01T00:00:00Z')`)
	check := func(pending bool) {
		t.Helper()
		warned := false
		for _, f := range CheckUpgrade(t.Context(), db.DB, path).Findings {
			switch f.Code {
			case "no_administrator_left":
				if strings.Contains(f.Action, "After the upgrade") != pending {
					t.Errorf("wrong warning timing: %s", f.Action)
				}
				warned = f.Severity == "warning" && strings.Contains(f.Action, RestoreAccountCommand)
			case "suspended_accounts":
				t.Error("reported a new suspension")
			}
		}
		if !warned {
			t.Error("missing administrator recovery warning")
		}
	}
	check(true)
	var log strings.Builder
	if err := Migrate(t.Context(), db.DB, slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), RestoreAccountCommand) {
		t.Error("migration omitted recovery instructions")
	}
	check(false)
	lines, err := OpenAccountReviews(t.Context(), db.DB)
	if err != nil || len(lines) != 1 || !strings.Contains(lines[0], RestoreAccountCommand) {
		t.Errorf("expected only the recovery warning, got %v, %v", lines, err)
	}
}

func TestExternalAdministratorWarningRequiresSuspension(t *testing.T) {
	t.Setenv("CREWSHIP_OWNER_EMAIL", "")
	db, path := upgradeFixture(t)
	mustExec(t, db.DB, `INSERT INTO users(id,email,instance_role) VALUES('admin','admin@example.test','ADMIN'),('other','other@example.test',NULL);
		INSERT INTO accounts(id,userId,type,provider,providerAccountId) VALUES('oauth','admin','oauth','google','g')`)
	check := func(want bool) {
		t.Helper()
		warned := false
		for _, f := range CheckUpgrade(t.Context(), db.DB, path).Findings {
			if f.Code == "administrator_unconfirmed" {
				warned = true
			}
		}
		if warned != want {
			t.Errorf("external sign-in warning = %v, want %v", warned, want)
		}
	}
	check(false)
	var log strings.Builder
	if err := Migrate(t.Context(), db.DB, slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), RestoreAccountCommand) {
		t.Error("migration warned without suspensions")
	}
	for _, suspended := range []bool{false, true} {
		if suspended {
			mustExec(t, db.DB, `UPDATE users SET suspended_at='2026-12-01T00:00:00Z' WHERE id='other'`)
		}
		check(suspended)
		lines, err := OpenAccountReviews(t.Context(), db.DB)
		if err != nil || strings.Contains(strings.Join(lines, " "), RestoreAccountCommand) != suspended {
			t.Errorf("suspended=%v, got %v, %v", suspended, lines, err)
		}
	}
}
