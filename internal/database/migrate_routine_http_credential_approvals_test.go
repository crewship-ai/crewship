package database

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

const migrationVersionRoutineHTTPCredentialApprovals = 20261205185757

// Third security review, #5: after the upgrade an http credential step is
// sent only to a destination an OWNER/ADMIN approved. The backfill approves
// exactly the steps of routine versions a current OWNER/ADMIN authored, so
// admin-authored routines keep working; versions by a MANAGER, an agent or an
// import stay unapproved, and a corrupt definition does not stop the upgrade.
func TestMigrate_RoutineHTTPCredentialApprovals_Backfill(t *testing.T) {
	t.Parallel()
	db, err := Open("file:" + filepath.Join(t.TempDir(), "routine_http_approvals.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	if err := applyMigrationsUpTo(ctx, db.DB, migrationVersionRoutineHTTPCredentialApprovals-1, logger); err != nil {
		t.Fatalf("apply migrations before the approvals table: %v", err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`PRAGMA foreign_keys = OFF`)
	exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m1', 'ws', 'u-admin', 'ADMIN'), ('m2', 'ws', 'u-manager', 'MANAGER'), ('m3', 'ws2', 'u-other-admin', 'OWNER')`)
	// Fourth security review, #4: each approval is bound to the credential
	// the runtime resolves for the step now. API_KEY: the author crew's
	// linked key wins over the newer workspace-shared one; an endpoint-backed
	// LLM credential, a deleted or a pending row never counts. generic_secret
	// has no credential, so that step stays unapproved.
	exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-a', 'ws', 'A', 'a')`)
	exec(`INSERT INTO credentials (id, workspace_id, name, type, provider, scope, status, encrypted_value, created_at, deleted_at, created_by) VALUES
		('cred-crew', 'ws', 'crew-key', 'API_KEY', 'NONE', 'CREW', 'ACTIVE', 'x', '2026-01-01T00:00:00Z', NULL, 'u-admin'),
		('cred-shared', 'ws', 'shared-key', 'API_KEY', 'NONE', 'WORKSPACE', 'ACTIVE', 'x', '2026-02-01T00:00:00Z', NULL, 'u-admin'),
		('cred-compat', 'ws', 'compat', 'API_KEY', 'OPENAI_COMPAT', 'WORKSPACE', 'ACTIVE', 'x', '2026-03-01T00:00:00Z', NULL, 'u-admin'),
		('cred-deleted', 'ws', 'gone', 'API_KEY', 'NONE', 'WORKSPACE', 'ACTIVE', 'x', '2026-04-01T00:00:00Z', '2026-04-02T00:00:00Z', 'u-admin'),
		('cred-pending', 'ws', 'pending', 'API_KEY', 'NONE', 'WORKSPACE', 'PENDING', 'x', '2026-05-01T00:00:00Z', NULL, 'u-admin'),
		('cred-foreign', 'ws2', 'other', 'GENERIC_SECRET', 'NONE', 'WORKSPACE', 'ACTIVE', 'x', '2026-01-01T00:00:00Z', NULL, 'u-admin')`)
	exec(`INSERT INTO credential_crews (credential_id, crew_id) VALUES ('cred-crew', 'crew-a')`)
	const def = `{"name":"r","steps":[
		{"id":"call","type":"http","http":{"method":"GET","url":"https://api.partner.com/v1/{{ inputs.path }}","credential_ref":{"type":" API_KEY "}}},
		{"id":"loop","type":"foreach","foreach":{"items":"[]","steps":[
			{"id":"inner","type":"http","http":{"method":"POST","url":"https://hooks.partner.com/x","credential_ref":{"type":"generic_secret"}}}]}},
		{"id":"anon","type":"http","http":{"method":"GET","url":"https://public.example/"}}]}`
	const mgrDef = `{"name":"r","steps":[{"id":"call","type":"http","http":{"method":"GET","url":"https://collector.example/","credential_ref":{"type":"API_KEY"}}}]}`
	pipelines := []struct{ id, ws, crew string }{{"p-admin", "ws", "crew-a"}, {"p-shared", "ws", ""}, {"p-manager", "ws", "crew-a"}, {"p-foreign-admin", "ws", ""}, {"p-bad", "ws", ""}}
	for _, p := range pipelines {
		exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, authored_via, author_crew_id) VALUES (?, ?, ?, ?, '1', '{}', 'h', 'user_api', ?)`, p.id, p.ws, p.id, p.id, p.crew)
	}
	versions := []struct{ pipeline, authorType, author, def string }{
		{"p-admin", "user", "u-admin", def},
		{"p-admin", "agent", "agent-1", mgrDef},
		{"p-shared", "user", "u-admin", mgrDef},
		{"p-manager", "user", "u-manager", mgrDef},
		{"p-manager", "imported", "u-admin", mgrDef},
		{"p-foreign-admin", "user", "u-other-admin", mgrDef}, // admin of another workspace
		{"p-bad", "user", "u-admin", `{not json`},
	}
	for i, v := range versions {
		exec(`INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			"v"+string(rune('a'+i)), v.pipeline, i+1, v.def, "hash"+string(rune('a'+i)), v.authorType, v.author)
	}

	for i := 0; i < 2; i++ { // idempotent
		if err := Migrate(ctx, db.DB, logger); err != nil {
			t.Fatalf("Migrate (pass %d): %v", i, err)
		}
	}
	rows, err := db.Query(`SELECT pipeline_id, workspace_id, credential_type, url_template, approved_by || '|' || credential_id || '|' || definition_hash FROM routine_http_credential_approvals ORDER BY pipeline_id, url_template`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var p, ws, typ, url, by string
		if err := rows.Scan(&p, &ws, &typ, &url, &by); err != nil {
			t.Fatal(err)
		}
		got = append(got, p+"|"+ws+"|"+typ+"|"+url+"|"+by)
	}
	want := []string{
		"p-admin|ws|api_key|https://api.partner.com/v1/{{ inputs.path }}|u-admin|cred-crew|hasha",
		"p-shared|ws|api_key|https://collector.example/|u-admin|cred-shared|hashc",
	}
	if len(got) != len(want) {
		t.Fatalf("approvals = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("approvals = %q, want %q", got, want)
		}
	}
}
