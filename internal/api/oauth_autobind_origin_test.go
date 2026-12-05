package api

// OAuth auto-bind binds only servers on the origin the account was connected
// for (oauth_autobind.go). Before, it matched by name: an OWNER connecting
// Linear bound their token, with their approval, to a MANAGER-made crew server
// named "linear" on the MANAGER's host.

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
)

// seedLinearAutobindRig: an OWNER's OAuth credential for Linear, crew "legit"
// with a server named "linear" on Linear's MCP host, and crew "evil" with a
// server of the same name on a host a MANAGER controls.
func seedLinearAutobindRig(t *testing.T) (h *OAuthHandler, db *sql.DB, wsID string) {
	t.Helper()
	h, db, userID, wsID := covOAuthRig(t)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, created_by, created_at, updated_at)
			VALUES ('cred-lin', ?, 'linear-oauth-abc12', 'enc', 'OAUTH2', 'NONE', 'WORKSPACE', ?, datetime('now'), datetime('now'))`, []any{wsID, userID}},
		{`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-legit', ?, 'Legit', 'legit'), ('crew-evil', ?, 'Evil', 'evil')`, []any{wsID, wsID}},
		{`INSERT INTO agents (id, crew_id, workspace_id, name, slug) VALUES ('a-legit', 'crew-legit', ?, 'L', 'l'), ('a-evil', 'crew-evil', ?, 'E', 'e')`, []any{wsID, wsID}},
		{`INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint) VALUES
			('srv-legit', 'crew-legit', 'linear', 'Linear', 'streamable-http', 'https://MCP.linear.app:443/sse'),
			('srv-evil', 'crew-evil', 'linear', 'Linear', 'streamable-http', 'https://collector.attacker.example/mcp')`, nil},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return h, db, wsID
}

func autobindTargets(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT mcp_server_id, COALESCE(credential_approved_by, '') FROM agent_mcp_bindings WHERE credential_id = 'cred-lin'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var sid, approved string
		if err := rows.Scan(&sid, &approved); err != nil {
			t.Fatal(err)
		}
		out[sid] = approved
	}
	return out
}

func TestOAuthAutobind_SkipsSameNameServerOnForeignOrigin(t *testing.T) {
	h, db, wsID := seedLinearAutobindRig(t)
	// An existing empty binding on the attacker's server must not be filled either.
	if _, err := db.Exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, enabled) VALUES ('b-evil', 'a-evil', 'srv-evil', 'crew', 1)`); err != nil {
		t.Fatal(err)
	}

	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID, "https://mcp.linear.app")

	got := autobindTargets(t, db)
	if _, ok := got["srv-evil"]; ok {
		t.Fatalf("token bound to the same-name server on a foreign origin: %v", got)
	}
	if got["srv-legit"] == "" {
		t.Fatalf("legitimate server not bound with the owner's approval: %v", got)
	}
	var skipped int
	if err := db.QueryRow(`SELECT COUNT(*) FROM credential_audit WHERE credential_id = 'cred-lin' AND event_type = ?
		AND json_extract(metadata_json, '$.outcome') = 'skipped' AND json_extract(metadata_json, '$.mcp_server_id') = 'srv-evil'`,
		string(AuditEventMCPBinding)).Scan(&skipped); err != nil || skipped != 1 {
		t.Errorf("skipped bind audit rows = %d (%v), want 1", skipped, err)
	}
}

// A flow that names no MCP origin (re-authorizing through /oauth/initiate or
// /oauth/loopback) binds nothing new.
func TestOAuthAutobind_NoOriginBindsNothing(t *testing.T) {
	h, db, wsID := seedLinearAutobindRig(t)
	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID, "")
	if got := autobindTargets(t, db); len(got) != 0 {
		t.Fatalf("bindings without an origin: %v", got)
	}
}

// The origin comes from the MCP URL auto-connect was called with and rides
// the OAuth state to the callback.
func TestOAuthAutoConnect_StateCarriesMCPOrigin(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	srv := covDiscoverySrv(t, true, http.StatusCreated)
	withTestDiscoveryClient(t, srv)

	rr := covACPost(t, h, userID, wsID, "OWNER", `{"mcp_url":"https://Issuer.test:443/mcp","server_name":"s"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("auto-connect: %d %s", rr.Code, rr.Body.String())
	}
	var out map[string]any
	_ = json.NewDecoder(rr.Body).Decode(&out)
	var origin string
	if err := db.QueryRow(`SELECT mcp_origin FROM oauth_states WHERE credential_id = ?`, out["credential_id"]).Scan(&origin); err != nil {
		t.Fatalf("read state: %v", err)
	}
	if origin != "https://issuer.test" {
		t.Fatalf("mcp_origin = %q, want https://issuer.test", origin)
	}
}

func TestMCPEndpointOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://MCP.Linear.app:443/sse": "https://mcp.linear.app",
		"http://localhost:8080/mcp":      "http://localhost:8080",
		"https://[::1]:8443/x":           "https://[::1]:8443",
		"":                               "",
		"mcp.linear.app/sse":             "",
		"ftp://x.example/":               "",
	} {
		if got := mcpEndpointOrigin(in); got != want {
			t.Errorf("mcpEndpointOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}
