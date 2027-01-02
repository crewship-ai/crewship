package database

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"testing"
)

// deletedCredentialBindingsVersion is the repair migration under test.
const deletedCredentialBindingsVersion = 20261211100200

// Credential delete soft-deleted the credential and cleared its links outside
// that transaction, so a failure in between left the links behind. The
// migration removes every link of a deleted or missing credential and keeps
// those of a live one. The pre-fix state is reconstructed by seeding the
// links, clearing the migration's ledger row and migrating again.
func TestMigrateRemovesDeletedCredentialBindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := openMigratedTestDB(t)

	for _, s := range []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws_d','D','ws-d')`,
		`INSERT INTO users (id, email) VALUES ('u_d','d@example.com')`,
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew_d','ws_d','Crew','crew-d')`,
		`INSERT INTO agents (id, crew_id, workspace_id, name, slug) VALUES ('ag_d','crew_d','ws_d','A','agent-d'),
		                                                                   ('ag_l','crew_d','ws_d','L','agent-l')`,
		`INSERT INTO credentials (id, workspace_id, name, encrypted_value, created_by, deleted_at)
		   VALUES ('cred_live','ws_d','LIVE','m-live','u_d',NULL),
		          ('cred_del','ws_d','DEL','m-del','u_d','2026-11-01T00:00:00Z'),
		          ('cred_gone','ws_d','GONE','m-gone','u_d',NULL)`,
		`INSERT INTO credential_audit (id, credential_id, workspace_id, event_type, occurred_at)
		   VALUES ('aud_del','cred_del','ws_d','REVOKE','2026-11-01T00:00:00Z')`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("seed %q: %v", s, err)
		}
	}
	for _, c := range []string{"live", "del", "gone"} {
		for _, s := range []string{
			`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('ac_' || ?1, 'ag_d', 'cred_' || ?1, 'ENV_' || ?1)`,
			`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, expires_at, lease_source)
			   VALUES ('lease_' || ?1, 'ag_l', 'cred_' || ?1, 'LEASE_' || ?1, '2099-01-01T00:00:00Z', 'manual')`,
			`INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, crew_id, slot)
			   VALUES ('cb_' || ?1, 'ws_d', 'cred_' || ?1, 'CREW', 'crew_d', 'SLOT_' || ?1)`,
			`INSERT INTO credential_crews (credential_id, crew_id) VALUES ('cred_' || ?1, 'crew_d')`,
			`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint)
			   VALUES ('srv_' || ?1, 'ws_d', 'srv-' || ?1, 'd', 'streamable-http', 'https://mcp.example.com')`,
			`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, credential_approved_by)
			   VALUES ('mcp_' || ?1, 'ag_d', 'srv_' || ?1, 'workspace', 'cred_' || ?1, 'u_d')`,
		} {
			if _, err := db.Exec(s, c); err != nil {
				t.Fatalf("seed %q for %s: %v", s, c, err)
			}
		}
	}
	// A credential whose row is gone entirely: only reachable with foreign
	// keys off, as on databases that predate their enforcement.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		`PRAGMA foreign_keys = OFF`,
		`DELETE FROM credentials WHERE id = 'cred_gone'`,
		`PRAGMA foreign_keys = ON`,
	} {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			t.Fatalf("seed %q: %v", s, err)
		}
	}
	conn.Close()

	reapply := func() {
		t.Helper()
		if _, err := db.Exec(`DELETE FROM _migrations WHERE version = ?`, deletedCredentialBindingsVersion); err != nil {
			t.Fatalf("clear migration marker: %v", err)
		}
		if err := Migrate(ctx, db.DB, silent); err != nil {
			t.Fatalf("re-Migrate: %v", err)
		}
	}
	count := func(q, cred string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(q, cred).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	// Every column of every credential row, as one string.
	credentialRows := func() string {
		t.Helper()
		rows, err := db.Query(`SELECT * FROM credentials ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var out string
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintf("%v;", vals)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := credentialRows()
	check := func(round string) {
		t.Helper()
		for _, tc := range []struct {
			cred string
			want int
		}{{"cred_live", 1}, {"cred_del", 0}, {"cred_gone", 0}} {
			if n := count(`SELECT COUNT(*) FROM agent_credentials WHERE credential_id = ? AND expires_at IS NULL`, tc.cred); n != tc.want {
				t.Errorf("%s: %s grants = %d, want %d", round, tc.cred, n, tc.want)
			}
			if n := count(`SELECT COUNT(*) FROM agent_credentials WHERE credential_id = ? AND expires_at IS NOT NULL`, tc.cred); n != tc.want {
				t.Errorf("%s: %s leases = %d, want %d", round, tc.cred, n, tc.want)
			}
			if n := count(`SELECT COUNT(*) FROM credential_bindings WHERE credential_id = ?`, tc.cred); n != tc.want {
				t.Errorf("%s: %s slot bindings = %d, want %d", round, tc.cred, n, tc.want)
			}
			if n := count(`SELECT COUNT(*) FROM credential_crews WHERE credential_id = ?`, tc.cred); n != tc.want {
				t.Errorf("%s: %s crew links = %d, want %d", round, tc.cred, n, tc.want)
			}
		}
		// The MCP bindings all stay; only a dead credential is cleared from them.
		for _, tc := range []struct {
			binding, wantCred, wantApprover string
		}{{"mcp_live", "cred_live", "u_d"}, {"mcp_del", "", ""}, {"mcp_gone", "", ""}} {
			var cred, approver sql.NullString
			if err := db.QueryRow(`SELECT credential_id, credential_approved_by FROM agent_mcp_bindings WHERE id = ?`,
				tc.binding).Scan(&cred, &approver); err != nil {
				t.Fatalf("%s: read %s: %v", round, tc.binding, err)
			}
			if cred.String != tc.wantCred || approver.String != tc.wantApprover ||
				(tc.wantCred == "" && (cred.Valid || approver.Valid)) {
				t.Errorf("%s: %s credential=%v approver=%v, want %q/%q", round, tc.binding, cred, approver, tc.wantCred, tc.wantApprover)
			}
		}
		// The credentials and their history are never touched.
		if got := credentialRows(); got != before {
			t.Errorf("%s: credentials changed:\n got %s\nwant %s", round, got, before)
		}
		if n := count(`SELECT COUNT(*) FROM credential_audit WHERE credential_id = ?`, "cred_del"); n != 1 {
			t.Errorf("%s: credential_audit rows = %d, want the 1 seeded", round, n)
		}
	}

	reapply()
	check("first run")
	reapply()
	check("second run")
}
