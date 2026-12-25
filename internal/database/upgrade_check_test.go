package database

import (
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

func upgradeFixture(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.db")
	db, err := Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := applyMigrationsUpTo(t.Context(), db.DB, rc5Version, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	return db, path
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
	if r.Blocked || !r.Complete || len(r.Findings) != 0 {
		t.Fatalf("checked changes already applied: %+v", r)
	}
}
