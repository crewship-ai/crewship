package database

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

// agent_credential_ids: a template deploy linked agent credentials without an
// id, and the revoke on agent, crew and workspace delete refused such a grant,
// so the workspace could not be deleted. The migration gives existing grants an
// id and fills the id of any later row that arrives without one (a restore of
// a backup taken before the fix carries the same rows).
func TestMigrate_AgentCredentialIDs_RepairsAndFills(t *testing.T) {
	db := migrationBoundaryDB(t, `PRAGMA foreign_keys=ON`)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := ensureMigrationsTable(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var before, rest []migration
	for _, m := range migrations {
		if m.version < 20261209210437 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	if len(rest) == 0 || rest[0].name != "agent_credential_ids" {
		t.Fatalf("agent_credential_ids is not the next migration after the boundary: %+v", rest)
	}
	if err := applyRegistry(t.Context(), db, before, logger); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws', 'WS', 'ws')`,
		`INSERT INTO users (id, email, full_name) VALUES ('u', 'u@example.com', 'U')`,
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('c', 'ws', 'C', 'c')`,
		`INSERT INTO agents (id, crew_id, workspace_id, name, slug) VALUES ('a', 'c', 'ws', 'A', 'a')`,
		`INSERT INTO credentials (id, workspace_id, name, encrypted_value, created_by) VALUES ('k1', 'ws', 'K1', 'enc', 'u')`,
		`INSERT INTO credentials (id, workspace_id, name, encrypted_value, created_by) VALUES ('k2', 'ws', 'K2', 'enc', 'u')`,
		`INSERT INTO credentials (id, workspace_id, name, encrypted_value, created_by) VALUES ('k3', 'ws', 'K3', 'enc', 'u')`,
		// The shape the template deploy wrote before the fix.
		`INSERT INTO agent_credentials (agent_id, credential_id, env_var_name) VALUES ('a', 'k1', 'K1')`,
		`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('kept', 'a', 'k2', 'K2')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := applyRegistry(t.Context(), db, rest, logger); err != nil {
		t.Fatal(err)
	}

	idOf := func(cred string) string {
		t.Helper()
		var id *string
		if err := db.QueryRow(`SELECT id FROM agent_credentials WHERE credential_id = ?`, cred).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id == nil {
			t.Fatalf("grant of %s has no id", cred)
		}
		return *id
	}
	repaired := idOf("k1")
	if !strings.HasPrefix(repaired, "ac") || len(repaired) != 26 {
		t.Fatalf("repaired id = %q", repaired)
	}
	if got := idOf("k2"); got != "kept" {
		t.Fatalf("an existing id changed to %q", got)
	}

	// A row that still arrives without an id gets one at insert.
	if _, err := db.Exec(`INSERT INTO agent_credentials (agent_id, credential_id, env_var_name) VALUES ('a', 'k3', 'K3')`); err != nil {
		t.Fatal(err)
	}
	filled := idOf("k3")
	if !strings.HasPrefix(filled, "ac") || filled == repaired {
		t.Fatalf("filled id = %q (repaired %q)", filled, repaired)
	}
	var nulls int
	if err := db.QueryRow(`SELECT count(*) FROM agent_credentials WHERE id IS NULL`).Scan(&nulls); err != nil || nulls != 0 {
		t.Fatalf("grants without id = %d, %v", nulls, err)
	}
}
