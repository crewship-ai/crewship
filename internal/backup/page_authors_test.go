package backup_test

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// Whoever saved a page version or set a panel rule may have left the workspace
// since; both columns are ON DELETE SET NULL and nothing else need name them.
// The users scope carries them, or the rows' foreign keys fail on an empty
// server.
func TestPageAuthorsOnly_RoundTrip(t *testing.T) {
	ctx := t.Context()
	source := testutil.MigratedSQLDB(t)
	if _, err := source.ExecContext(ctx, `
		INSERT INTO users(id,email) VALUES ('rule-setter','rule@example.test'), ('version-author','version@example.test'), ('foreign-setter','foreign@example.test');
		INSERT INTO workspaces(id,name,slug) VALUES ('ws','WS','ws'), ('foreign-ws','Foreign','foreign-ws');
		INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew','ws','Engine','engine'), ('foreign-crew','foreign-ws','Foreign','foreign');
		INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent','ws','crew','Agent','agent');
		INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES
		  ('page','ws','p','P','crew','{}'), ('foreign-page','foreign-ws','p','P','foreign-crew','{}');
		INSERT INTO page_versions(page_id,seq,spec_json,author_user_id) VALUES
		  ('page',1,'{}','version-author'), ('foreign-page',1,'{}','foreign-setter');
		INSERT INTO page_rule_authors(page_id,panel_id,kind,fingerprint,set_by_user_id,set_by_agent_id,target_crew_id,set_at) VALUES
		  ('page','a','wake','f','rule-setter',NULL,'crew','2026-12-22T00:00:00Z'),
		  ('page','b','wake','f',NULL,'agent','crew','2026-12-22T00:00:00Z'),
		  ('foreign-page','a','wake','f','foreign-setter',NULL,'foreign-crew','2026-12-22T00:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}
	dump, err := backup.DumpWorkspace(ctx, source, "ws")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(dump.Tables["users"]); n != 2 {
		t.Fatalf("dumped users = %d, want the rule setter and the version author: %+v", n, dump.Tables["users"])
	}
	target := testutil.MigratedSQLDB(t)
	if err := backup.RestoreDump(ctx, target, dump); err != nil {
		t.Fatalf("restore to an empty server: %v", err)
	}
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM page_rule_authors WHERE target_crew_id = 'crew' AND (set_by_user_id = 'rule-setter' OR set_by_agent_id = 'agent')`: 2,
		`SELECT COUNT(*) FROM page_versions WHERE author_user_id = 'version-author'`:                                                             1,
		`SELECT COUNT(*) FROM users WHERE id = 'foreign-setter'`:                                                                                 0,
		`SELECT COUNT(*) FROM pragma_foreign_key_check`:                                                                                          0,
	} {
		var got int
		if err := target.QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %d (%v), want %d", query, got, err, want)
		}
	}
}

// A backup made before the users scope covered them names people it does not
// carry. They restore as unknown authors; a person the target knows stays.
func TestPageAuthorsMissingFromAnOldBackup(t *testing.T) {
	ctx := t.Context()
	source := testutil.MigratedSQLDB(t)
	if _, err := source.ExecContext(ctx, `
		INSERT INTO users(id,email) VALUES ('gone','gone@example.test'), ('stayed','stayed@example.test');
		INSERT INTO workspaces(id,name,slug) VALUES ('ws','WS','ws');
		INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew','ws','Engine','engine');
		INSERT INTO crew_members(id,crew_id,user_id) VALUES ('cm','crew','stayed');
		INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES ('page','ws','p','P','crew','{}');
		INSERT INTO page_versions(page_id,seq,spec_json,author_user_id) VALUES ('page',1,'{}','gone'), ('page',2,'{}','stayed');
		INSERT INTO page_rule_authors(page_id,panel_id,kind,fingerprint,set_by_user_id,set_at) VALUES
		  ('page','a','wake','f','gone','2026-12-22T00:00:00Z'), ('page','b','wake','f','stayed','2026-12-22T00:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}
	dump, err := backup.DumpWorkspace(ctx, source, "ws")
	if err != nil {
		t.Fatal(err)
	}
	var kept []map[string]any
	for _, u := range dump.Tables["users"] {
		if u["id"] != "gone" {
			kept = append(kept, u)
		}
	}
	dump.Tables["users"] = kept
	target := testutil.MigratedSQLDB(t)
	if err := backup.RestoreDump(ctx, target, dump); err != nil {
		t.Fatalf("restore of an older backup: %v", err)
	}
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM page_versions WHERE seq = 1 AND author_user_id IS NULL`:             1,
		`SELECT COUNT(*) FROM page_versions WHERE author_user_id = 'stayed'`:                      1,
		`SELECT COUNT(*) FROM page_rule_authors WHERE panel_id = 'a' AND set_by_user_id IS NULL`:  1,
		`SELECT COUNT(*) FROM page_rule_authors WHERE panel_id = 'b' AND set_by_user_id='stayed'`: 1,
	} {
		var got int
		if err := target.QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %d (%v), want %d", query, got, err, want)
		}
	}
}

// A database from before the table dumps its version authors all the same.
func TestPageAuthorsScope_OlderSchema(t *testing.T) {
	ctx := t.Context()
	source := testutil.MigratedSQLDB(t)
	if _, err := source.ExecContext(ctx, `
		DROP TABLE page_rule_authors;
		INSERT INTO users(id,email) VALUES ('version-author','version@example.test');
		INSERT INTO workspaces(id,name,slug) VALUES ('ws','WS','ws');
		INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew','ws','Engine','engine');
		INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES ('page','ws','p','P','crew','{}');
		INSERT INTO page_versions(page_id,seq,spec_json,author_user_id) VALUES ('page',1,'{}','version-author');
	`); err != nil {
		t.Fatal(err)
	}
	dump, err := backup.DumpWorkspace(ctx, source, "ws")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(dump.Tables["users"]); n != 1 {
		t.Fatalf("dumped users = %d, want 1", n)
	}
}
