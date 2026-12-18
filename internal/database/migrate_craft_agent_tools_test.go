package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/featureflags"
)

// craftAgentToolsVersion creates craft_agent_requests and
// craft_agent_confirmations and seeds the craft_agent_tools_<app> flags off.
const craftAgentToolsVersion = 20261218140802

var craftAgentToolApps = []string{"gridcraft", "wordcraft", "cadcraft", "figcraft", "pdfcraft"}

// Fresh installs and upgrades enable previously untouched native tools. An administrator's existing row (any id) keeps
// its value; the statement re-runs harmlessly; deleting a workspace or a page
// removes its ledger and questions.
func TestCraftAgentToolsMigrationFreshAndUpgrade(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name      string
		upgrade   bool
		before    string
		want      map[string]bool
		workspace map[string]bool
	}{
		{name: "fresh install"},
		{name: "upgrade with data", upgrade: true},
		{
			name:    "upgrade keeps an administrator's row",
			upgrade: true,
			before:  `INSERT INTO feature_flags(id,key,description,enabled,percentage) VALUES('admin-made','craft_agent_tools_wordcraft','ours',0,100)`,
			want:    map[string]bool{"wordcraft": false},
		},
		{
			name:    "upgrade respects disabled seeds and both workspace override directions",
			upgrade: true,
			// The API writes RFC3339 updated_at even for a same-second opt-out.
			before: `INSERT INTO feature_flags(id,key,enabled,percentage,created_at,updated_at) VALUES
                ('ff_craft_agent_tools_wordcraft','craft_agent_tools_wordcraft',0,100,'2026-12-17 12:00:00','2026-12-17T12:00:00Z'),
                ('ff_craft_agent_tools_gridcraft_structural','craft_agent_tools_gridcraft_structural',0,100,'2026-12-17 12:00:00','2026-12-17T12:00:01Z'),
                ('ff_craft_agent_tools_figcraft','craft_agent_tools_figcraft',0,25,'2026-12-17 12:00:00','2026-12-17 12:00:00'),
                ('ff_craft_agent_tools_pdfcraft','craft_agent_tools_pdfcraft',0,100,'2026-12-17 12:00:00','2026-12-17 12:00:00');
                INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES
                ('keep-on','ff_craft_agent_tools_wordcraft','ws-1',1),
                ('keep-off','ff_craft_agent_tools_pdfcraft','ws-1',0);`,
			want:      map[string]bool{"wordcraft": false, "gridcraft_structural": false, "figcraft": false},
			workspace: map[string]bool{"wordcraft": true, "pdfcraft": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := Open(filepath.Join(t.TempDir(), "craft.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ctx := t.Context()
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, q, args...); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			if err = ensureMigrationsTable(ctx, db.DB); err != nil {
				t.Fatal(err)
			}
			var body string
			if tc.upgrade {
				var baseline []migration
				for _, m := range migrations {
					if m.version < craftAgentToolsVersion {
						baseline = append(baseline, m)
					}
					if m.version == craftAgentToolsVersion {
						body = m.sql
					}
				}
				if err = applyRegistry(ctx, db.DB, baseline, logger); err != nil {
					t.Fatal(err)
				}
				var n int
				if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name IN ('craft_agent_requests','craft_agent_confirmations')`).Scan(&n); err != nil || n != 0 {
					t.Fatalf("baseline already has the tables: %d %v", n, err)
				}
				exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws-1','ws-1','ws-1')`)
				exec(`INSERT INTO users(id,email) VALUES('o','o@example.test')`)
				exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('p-1','ws-1','p-1','p-1','o','{}')`)
				if tc.before != "" {
					exec(tc.before)
				}
			}
			if err = applyRegistry(ctx, db.DB, migrations, logger); err != nil {
				t.Fatal(err)
			}
			if !tc.upgrade {
				for _, m := range migrations {
					if m.version == craftAgentToolsVersion {
						body = m.sql
					}
				}
				exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws-1','ws-1','ws-1')`)
				exec(`INSERT INTO users(id,email) VALUES('o','o@example.test')`)
				exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('p-1','ws-1','p-1','p-1','o','{}')`)
			}
			if body == "" {
				t.Fatalf("v%d not in registry", craftAgentToolsVersion)
			}
			exec(body) // re-running changes nothing and does not fail

			for _, app := range append(craftAgentToolApps, "gridcraft_structural") {
				var rows int
				if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM feature_flags WHERE key=?`, "craft_agent_tools_"+app).Scan(&rows); err != nil || rows != 1 {
					t.Fatalf("%s: %d rows %v", app, rows, err)
				}
				on, err := featureflags.IsEnabled(ctx, db.DB, "ws-1", "craft_agent_tools_"+app)
				if err != nil {
					t.Fatal(err)
				}
				want, explicit := tc.want[app]
				if !explicit {
					want = true
				}
				local, overridden := tc.workspace[app]
				if !overridden {
					local = want
				}
				if on != local {
					t.Fatalf("%s enabled=%v want %v", app, on, local)
				}
				on, _ = featureflags.IsEnabled(ctx, db.DB, "ws-other", "craft_agent_tools_"+app)
				if on != want {
					t.Fatalf("%s in another workspace enabled=%v", app, on)
				}
			}

			// The seeded id is what a workspace override names (KONTRAKT 10).
			exec(`INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('o-1','ff_craft_agent_tools_cadcraft','ws-1',0)`)
			if on, _ := featureflags.IsEnabled(ctx, db.DB, "ws-1", "craft_agent_tools_cadcraft"); on {
				t.Fatal("workspace override on the seeded id does not turn cadcraft off")
			}
			if on, _ := featureflags.IsEnabled(ctx, db.DB, "ws-other", "craft_agent_tools_cadcraft"); !on {
				t.Fatal("one workspace's override changed another")
			}

			sha := strings.Repeat("a", 64)
			exec(`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,claim_until) VALUES('ws-1','p-1','run','r1','ag','set_cell',?,1)`, sha)
			exec(`INSERT INTO craft_agent_confirmations(id,workspace_id,page_id,chat_id,run_id,user_id,agent_id,app,tool,call_sha256,base_version,summary,expires_at) VALUES('cfm_12345678','ws-1','p-1','c','run','u','ag','pdfcraft','delete_pages',?,1,'Delete pages',1)`, sha)
			for _, bad := range []string{
				`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,claim_until) VALUES('ws-1','p-1','run','r1','ag','set_cell','` + sha + `',1)`,
				`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,claim_until) VALUES('ws-1','p-1','run','r2','ag','set_cell','short',1)`,
				`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,claim_until,state) VALUES('ws-1','p-1','run','r3','ag','set_cell','` + sha + `',1,'lost')`,
				`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,claim_until,outcome) VALUES('ws-1','p-1','run','r4','ag','set_cell','` + sha + `',1,'not json')`,
				`INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,claim_until) VALUES('ws-1','missing','run','r5','ag','set_cell','` + sha + `',1)`,
				`UPDATE craft_agent_confirmations SET state='maybe'`,
				`INSERT INTO craft_agent_confirmations(id,workspace_id,page_id,chat_id,run_id,user_id,agent_id,app,tool,call_sha256,base_version,summary,expires_at) VALUES('short','ws-1','p-1','c','run','u','ag','pdfcraft','delete_pages','` + sha + `',1,'x',1)`,
			} {
				if _, err := db.ExecContext(ctx, bad); err == nil {
					t.Fatalf("accepted: %s", bad)
				}
			}
			exec(`DELETE FROM pages WHERE id='p-1'`)
			var n int
			if err = db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM craft_agent_requests)+(SELECT COUNT(*) FROM craft_agent_confirmations)`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("page delete left %d rows (%v)", n, err)
			}
		})
	}
}

// craftAgentMessageDocumentsKeys rebuilds craft_agent_message_documents
// (20261218140804) with its message and chat keys.
const (
	craftAgentMessageDocumentsVersion     = 20261218140804
	craftAgentMessageDocumentsKeysVersion = 20261218140805
)

// An install that ran 20261218140804 keeps its rows whose message and chat
// exist and drops orphans; afterwards deleting a message, a chat or a page
// removes its rows. The widened consent trigger accepts the latest revision
// of any native Craft document and nothing else.
func TestCraftAgentMessageDocumentsUpgradeKeysAndConsentTrigger(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := Open(filepath.Join(t.TempDir(), "docs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	if err = ensureMigrationsTable(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	var baseline []migration
	found := 0
	for _, m := range migrations {
		if m.version < craftAgentMessageDocumentsKeysVersion {
			baseline = append(baseline, m)
		}
		if m.version == craftAgentMessageDocumentsVersion || m.version == craftAgentMessageDocumentsKeysVersion {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("found %d of the two migrations", found)
	}
	if err = applyRegistry(ctx, db.DB, baseline, logger); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO users(id,email) VALUES('u','u@example.test')`)
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','ws','ws')`)
	exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','ws','c','c')`)
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ag','ws','crew','a','a')`)
	exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('chat','ws','ag','u','private')`)
	for _, m := range []string{"m1", "m2", "m3"} {
		exec(`INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES(?,'chat','ag','user','x',datetime('now'),'u')`, m)
	}
	for _, p := range []string{"doc", "doc2", "proj"} {
		exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,'ws',?,?,'u','{}')`, p, p, p)
	}
	row := `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,version,created_at) VALUES(?,'ws','chat','u',?,'open_document',1,'2026-12-18T00:00:00Z')`
	exec(row, "m1", "doc")
	exec(row, "m2", "doc2")
	exec(row, "m3", "doc")
	exec(row, "gone", "doc") // the old table had no message key: an orphan
	if err = applyRegistry(ctx, db.DB, migrations, logger); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT COUNT(*) FROM craft_agent_message_documents`); n != 3 {
		t.Fatalf("%d rows after the rebuild, want 3 (orphan dropped)", n)
	}
	if _, err := db.ExecContext(ctx, row, "gone", "doc"); err == nil {
		t.Fatal("a row for a missing message is accepted")
	}
	exec(`DELETE FROM conversation_messages WHERE id='m1'`)
	exec(`DELETE FROM pages WHERE id='doc2'`)
	if n := count(`SELECT COUNT(*) FROM craft_agent_message_documents`); n != 1 {
		t.Fatalf("%d rows after message and page delete, want 1", n)
	}
	exec(`DELETE FROM chats WHERE id='chat'`)
	if n := count(`SELECT COUNT(*) FROM craft_agent_message_documents`); n != 0 {
		t.Fatalf("%d rows after chat delete", n)
	}

	// The consent trigger: the latest revision of any native Craft document.
	exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('chat2','ws','ag','u','private')`)
	exec(`INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES('m9','chat2','ag','user','x',datetime('now'),'u')`)
	exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('cad','ws','cad','cad','u','{}')`)
	exec(`INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version,shared_version,content_type) VALUES('ws','cad',3,3,'cadcraft')`)
	exec(`INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version,shared_version,content_type) VALUES('ws','proj',3,3,'artifact_project')`)
	ref := `INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at,consent_version) VALUES('m9','ws','u','chat2',?,datetime('now'),?)`
	for _, bad := range []struct {
		page string
		v    int
	}{{"cad", 2}, {"proj", 3}} {
		if _, err := db.ExecContext(ctx, ref, bad.page, bad.v); err == nil || !strings.Contains(err.Error(), "latest revision of a native Craft document") {
			t.Fatalf("consent %s@%d: %v", bad.page, bad.v, err)
		}
	}
	exec(ref, "cad", 3)
}
