package backup

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// A bundle from before the change brings Composio connections and copies of a
// key. They go through the same step as an upgrade, in a new database and in one
// where the workspace meanwhile connected its own; that one is left as it is.
func TestRestoreReplaySuspendsComposioConnections(t *testing.T) {
	ctx := t.Context()
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("0123456789abcdef", 4))
	t.Setenv("COMPOSIO_API_KEY", "")
	seal := func(key string) string {
		enc, err := encryption.Encrypt(key)
		if err != nil {
			t.Fatal(err)
		}
		return enc
	}
	connect := func(db *sql.DB, ws, id, key string) {
		t.Helper()
		execAll(t, db,
			[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,scope,created_by) VALUES('c_'||?1,?2,CASE ?1 WHEN 'live' THEN 'composio-managed-key 2' ELSE 'composio-managed-key' END,?3,'API_KEY','CUSTOM','WORKSPACE','u_cov_comp')`, id, ws, seal(key)},
			[]any{`INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,transport,endpoint,icon,created_at) VALUES('s_'||?1,?2,'composio-a_cov_comp-'||?1,'d','streamable-http','https://mcp.example.test','composio','2026-01-02T00:00:00Z')`, id, ws},
			[]any{`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id,created_at) VALUES('b_'||?1,'a_cov_comp','s_'||?1,'workspace','c_'||?1,'2026-01-02T00:00:00Z')`, id})
	}
	state := func(db *sql.DB, id string) string {
		t.Helper()
		var s string
		if err := db.QueryRow(`SELECT b.enabled||'/'||COALESCE(b.credential_id,'-')||'/'||s.enabled FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id=b.mcp_server_id WHERE b.id='b_'||?`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, tc := range []struct {
		name  string
		label any
		key   string
	}{
		{"copy of the default connector", nil, "ak_server"},
		{"own key", "", "ak_own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := openMigratedDBCov(t)
			ws, crew := seedCovWorkspace(t, source, "comp")
			execAll(t, source, []any{`INSERT INTO crew_members(id,crew_id,user_id) VALUES('cm_comp',?,'u_cov_comp')`, crew}) // so the bundle carries who saved the key
			connect(source, ws, "old", tc.key)
			execAll(t, source, []any{`INSERT INTO composio_settings(workspace_id,encrypted_api_key,label,default_user_id,default_mcp_server_id,updated_at) VALUES(?,?,?,'person','srv','2026-01-01T00:00:00Z')`, ws, seal(tc.key), tc.label})
			var version int
			if err := source.QueryRow(`SELECT version FROM _migrations WHERE name='composio_own_keys'`).Scan(&version); err != nil {
				t.Fatal(err)
			}
			dump, err := DumpWorkspace(ctx, source, ws)
			if err != nil {
				t.Fatal(err)
			}
			bundle := plaintextBundleFromDump(t, dump, withoutVersions(AppliedMigrationVersions(ctx, source), version))
			// The way that also brings the connections back is refused for now.
			restore := func(db *sql.DB) {
				t.Helper()
				res, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: bundle, Actor: covAdminActor(), postponed: true})
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(res.MigrationReplays, version) {
					t.Fatalf("replays %v", res.MigrationReplays)
				}
			}

			fresh := openMigratedDBCov(t)
			restore(fresh)
			if tc.label == nil && countRows(t, fresh, `SELECT count(*) FROM credentials WHERE id='c_old' AND status='REVOKED' AND name='composio-managed-key [retired:c_old]'`) != 1 {
				t.Error("restored server copy still reserves the managed credential name")
			}
			if got := state(fresh, "old"); got != "0/-/0" {
				t.Errorf("restored into a new database: %s, want it off", got)
			}
			if n := countRows(t, fresh, `SELECT count(*) FROM composio_settings WHERE (label IS NOT NULL) = ? AND default_user_id IS NULL`, tc.label != nil); n != 1 {
				t.Error("the restore changed who saved the key, or kept the default connector")
			}

			// The workspace lives on in a migrated database, with a key of its own
			// that was saved after the bundle was made.
			live := openMigratedDBCov(t)
			seedCovWorkspace(t, live, "comp")
			connect(live, ws, "live", "ak_live")
			execAll(t, live, []any{`INSERT INTO composio_settings(workspace_id,encrypted_api_key,label,default_user_id,default_mcp_server_id,updated_at) VALUES(?,?,'','person','srv','2026-06-01T00:00:00Z')`, ws, seal("ak_live")})
			restore(live)
			if got := state(live, "live"); got != "1/c_live/1" {
				t.Errorf("the connection made here: %s", got)
			}
			if n := countRows(t, live, `SELECT count(*) FROM composio_settings WHERE label = '' AND default_user_id = 'person'`); n != 1 {
				t.Error("the settings made here changed")
			}
			if got := state(live, "old"); got != "0/-/0" {
				t.Errorf("the restored connection next to another key: %s, want it off", got)
			}

			// Somebody removed the key here and the connection stayed. The key from
			// the bundle must not become the workspace's own under it.
			removed := openMigratedDBCov(t)
			seedCovWorkspace(t, removed, "comp")
			connect(removed, ws, "live", "ak_live")
			restore(removed)
			if got := state(removed, "live"); got != "1/c_live/1" {
				t.Errorf("the connection made here: %s", got)
			}
			if n := countRows(t, removed, `SELECT count(*) FROM composio_settings WHERE label IS NOT NULL`); n != 0 {
				t.Error("the restored key became the key of a workspace that already had connections")
			}

			// Into the workspace itself the connection does not come back, and
			// what is here stays.
			same := openMigratedDBCov(t)
			seedCovWorkspace(t, same, "comp")
			connect(same, ws, "live", "ak_live")
			if _, err := RestoreConfirmed(ctx, same, RestoreOptions{Path: bundle, Actor: covAdminActor()}); err != nil {
				t.Fatal(err)
			}
			if got := state(same, "live"); got != "1/c_live/1" {
				t.Errorf("the connection made here: %s", got)
			}
			if n := countRows(t, same, `SELECT count(*) FROM agent_mcp_bindings WHERE id='b_old'`); n != 0 {
				t.Error("the connection is assigned to the agent again")
			}
		})
	}
}
