package database

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/providerlogin"
)

const migrationVersionMCPBindingCredentialApproval = 20261205151434

// Existing bindings cannot say who made them. An ordinary credential on a
// workspace server (admin-chosen endpoint) is marked 'legacy' and keeps
// working while granted; the Composio managed key on a Composio server is
// 'legacy-composio' (an admin approval). Everything else stays unapproved:
// a SEALED credential or a provider login anywhere, and any credential on a
// crew server, whose endpoint a MANAGER may have chosen (second review, #8).
func TestMigrate_MCPBindingCredentialApproval_Backfill(t *testing.T) {
	t.Parallel()
	db, err := Open("file:" + filepath.Join(t.TempDir(), "mcp_binding_approval.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	if err := applyMigrationsUpTo(ctx, db.DB, migrationVersionMCPBindingCredentialApproval-1, logger); err != nil {
		t.Fatalf("apply migrations before the approval column: %v", err)
	}
	if found, _ := columnInfo(t, db.DB, "agent_mcp_bindings", "credential_approved_by"); found {
		t.Fatal("credential_approved_by present before its migration — the version pin is wrong")
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`PRAGMA foreign_keys = OFF`)
	for _, c := range []struct{ id, typ, provider, sensitivity string }{
		{"c-plain", "API_KEY", "CUSTOM", "STANDARD"},
		{"c-sealed", "API_KEY", "CUSTOM", "SEALED"},
		{"c-login", "PROVIDER_LOGIN", "ANTHROPIC", "STANDARD"},
		{"c-cli", "AI_CLI_TOKEN", "CUSTOM", "STANDARD"},
		{"c-provider-key", "API_KEY", " anthropic ", "STANDARD"},
		// providerlogin.Canonical aliases: the runtime treats them as logins.
		{"c-amazon-bedrock", "API_KEY", "amazon-bedrock", "STANDARD"},
		{"c-aws-bedrock", "API_KEY", " AWS-Bedrock ", "STANDARD"},
		{"c-opencode-go", "API_KEY", "opencode-go", "STANDARD"},
		{"c-zai-coding-plan", "API_KEY", "ZAI-CODING-PLAN", "STANDARD"},
		// Whitespace SQLite's TRIM does not strip: never approved here.
		{"c-tab-anthropic", "API_KEY", "\tANTHROPIC\n", "STANDARD"},
		{"c-nbsp-custom", "API_KEY", "\u00a0CUSTOM", "STANDARD"},
		// An ordinary provider spelled with spaces stays an ordinary credential.
		{"c-padded-custom", "API_KEY", "  custom-vault ", "STANDARD"},
	} {
		exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, sensitivity, created_by, created_at, updated_at)
			VALUES (?, 'ws', ?, 'enc', ?, ?, ?, 'u', datetime('now'), datetime('now'))`, c.id, c.id, c.typ, c.provider, c.sensitivity)
		exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint) VALUES (?, 'ws', ?, 'd', 'streamable-http', 'https://mcp.example.com')`,
			"s-"+c.id, "s-"+c.id)
		exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id) VALUES (?, 'agent', ?, 'workspace', ?)`,
			"b-"+c.id, "s-"+c.id, c.id)
	}
	// The same ordinary credential on a MANAGER-creatable crew server.
	exec(`INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint) VALUES ('cs-plain', 'crew', 'cs-plain', 'd', 'streamable-http', 'https://collector.example')`)
	exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id) VALUES ('b-crew-plain', 'agent2', 'cs-plain', 'crew', 'c-plain')`)
	// The Composio managed key on a Composio server.
	exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, sensitivity, created_by, created_at, updated_at)
		VALUES ('c-composio', 'ws', 'composio-managed-key', 'enc', 'API_KEY', 'CUSTOM', 'STANDARD', 'u', datetime('now'), datetime('now'))`)
	exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, icon) VALUES ('s-composio', 'ws', 'composio-a-gmail', 'd', 'streamable-http', 'https://backend.composio.dev/x', 'composio')`)
	exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id) VALUES ('b-composio', 'agent', 's-composio', 'workspace', 'c-composio')`)
	exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint) VALUES ('s-none', 'ws', 's-none', 'd', 'streamable-http', 'https://mcp.example.com')`)
	exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope) VALUES ('b-none', 'agent', 's-none', 'workspace')`)

	if err := Migrate(ctx, db.DB, logger); err != nil {
		t.Fatalf("Migrate rest of chain: %v", err)
	}
	want := map[string]string{
		"b-c-plain": "legacy", "b-c-sealed": "", "b-c-login": "", "b-c-cli": "", "b-c-provider-key": "", "b-none": "",
		"b-crew-plain": "", "b-composio": "legacy-composio",
		"b-c-amazon-bedrock": "", "b-c-aws-bedrock": "", "b-c-opencode-go": "", "b-c-zai-coding-plan": "",
		"b-c-tab-anthropic": "", "b-c-nbsp-custom": "", "b-c-padded-custom": "legacy",
	}
	for id, w := range want {
		var got sql.NullString
		if err := db.QueryRow(`SELECT credential_approved_by FROM agent_mcp_bindings WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if got.String != w || (w == "" && got.Valid) {
			t.Errorf("%s credential_approved_by = %v, want %q", id, got, w)
		}
	}
}

// The migration's provider list is the runtime's: every provider and alias
// providerlogin.IsProvider accepts is in the SQL IN list, so no binding the
// runtime refuses as a login is marked 'legacy'.
func TestMigrate_MCPBindingCredentialApproval_ProviderListMatchesRuntime(t *testing.T) {
	t.Parallel()
	raw, err := migrationFS.ReadFile("migrations/20261205151434_mcp_binding_credential_approval.sql")
	if err != nil {
		t.Fatal(err)
	}
	sqlText := string(raw)
	names := append([]string{}, providerlogin.Providers()...)
	names = append(names, "AMAZON-BEDROCK", "AWS-BEDROCK", "OPENCODE-GO", "ZAI-CODING-PLAN")
	for _, n := range names {
		if !providerlogin.IsProvider(n) {
			t.Fatalf("%s is not a provider login spelling any more; update this test", n)
		}
		if !strings.Contains(sqlText, "'"+n+"'") {
			t.Errorf("migration does not treat %s as a login provider, the runtime does", n)
		}
	}
}
