package api

// OAuth auto-bind binds only the one server the flow was started for, while it
// is on the origin the account was connected for, and only for agents of its
// crew (oauth_autobind.go). Before, it matched by name: an OWNER connecting
// Linear bound their token, with their approval, to a MANAGER-made crew server
// named "linear" on the MANAGER's host; matching by name and origin still
// approved it for every same-name server of every crew (second review, #5).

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

	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID, linearTarget("srv-legit"))
	// A flow started for the attacker's server (its id was sent) still binds
	// nothing there: the endpoint is not on the connected origin.
	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID, linearTarget("srv-evil"))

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

func linearTarget(serverID string) oauthBindTarget {
	return oauthBindTarget{origin: "https://mcp.linear.app", serverID: serverID, scope: "crew"}
}

// A flow that names no MCP server (re-authorizing through /oauth/initiate or
// /oauth/loopback, or an auto-connect without mcp_server_id) binds nothing new.
func TestOAuthAutobind_NoServerBindsNothing(t *testing.T) {
	h, db, wsID := seedLinearAutobindRig(t)
	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID, oauthBindTarget{})
	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID, oauthBindTarget{origin: "https://mcp.linear.app"})
	if got := autobindTargets(t, db); len(got) != 0 {
		t.Fatalf("bindings without a server: %v", got)
	}
}

// Second review, #5: the OWNER connects Linear for crew "legit". A MANAGER's
// crew has a same-name server on Linear's real host, a MANAGER agent has an
// empty binding to the workspace "linear" server, and another crew's agent
// has an empty binding to the legit crew's server. Only the legit crew's
// agents get the OWNER's token; nothing else is touched.
func TestOAuthAutobind_OnlyTheTargetServerAndItsCrew(t *testing.T) {
	h, db, wsID := seedLinearAutobindRig(t)
	for _, q := range []string{
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-mgr', '` + wsID + `', 'Mgr', 'mgr')`,
		`INSERT INTO agents (id, crew_id, workspace_id, name, slug) VALUES ('a-mgr', 'crew-mgr', '` + wsID + `', 'M', 'm')`,
		`INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint) VALUES
			('srv-mgr', 'crew-mgr', 'linear', 'Linear', 'streamable-http', 'https://mcp.linear.app/mcp')`,
		`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint) VALUES
			('srv-ws', '` + wsID + `', 'linear', 'Linear', 'streamable-http', 'https://mcp.linear.app/mcp')`,
		`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, enabled) VALUES
			('b-mgr', 'a-mgr', 'srv-mgr', 'crew', 1),
			('b-mgr-ws', 'a-mgr', 'srv-ws', 'workspace', 1),
			('b-cross', 'a-mgr', 'srv-legit', 'crew', 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID, linearTarget("srv-legit"))

	var bound []string
	rows, err := db.Query(`SELECT agent_id || '/' || mcp_server_id FROM agent_mcp_bindings WHERE credential_id = 'cred-lin' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		bound = append(bound, s)
	}
	if len(bound) != 1 || bound[0] != "a-legit/srv-legit" {
		t.Fatalf("token bound to %v, want only a-legit/srv-legit", bound)
	}

	// A flow for the workspace server binds nothing server-side either: the
	// admin binds its agents explicitly.
	h.autoBindCredentialToMCPServers(context.Background(), "cred-lin", wsID,
		oauthBindTarget{origin: "https://mcp.linear.app", serverID: "srv-ws", scope: "workspace"})
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM agent_mcp_bindings WHERE credential_id = 'cred-lin' AND mcp_server_id = 'srv-ws'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("workspace server bindings filled server-side: %d (%v)", n, err)
	}
}

// The origin comes from the MCP URL auto-connect was called with and rides
// the OAuth state to the callback.
func TestOAuthAutoConnect_StateCarriesMCPOrigin(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	srv := covDiscoverySrv(t, true, http.StatusCreated)
	withTestDiscoveryClient(t, srv)

	if _, err := db.Exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-s', ?, 'S', 's')`, wsID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, endpoint) VALUES ('srv-s', 'crew-s', 's', 'S', 'streamable-http', 'https://issuer.test/mcp')`); err != nil {
		t.Fatal(err)
	}

	rr := covACPost(t, h, userID, wsID, "OWNER", `{"mcp_url":"https://Issuer.test:443/mcp","server_name":"s","mcp_server_id":"srv-s"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("auto-connect: %d %s", rr.Code, rr.Body.String())
	}
	var out map[string]any
	_ = json.NewDecoder(rr.Body).Decode(&out)
	var origin, serverID, scope string
	if err := db.QueryRow(`SELECT mcp_origin, mcp_server_id, mcp_server_scope FROM oauth_states WHERE credential_id = ?`, out["credential_id"]).
		Scan(&origin, &serverID, &scope); err != nil {
		t.Fatalf("read state: %v", err)
	}
	if origin != "https://issuer.test" || serverID != "srv-s" || scope != "crew" {
		t.Fatalf("state = %q %q %q, want https://issuer.test srv-s crew", origin, serverID, scope)
	}

	// A server id that is not a live server of this workspace is refused.
	if rr := covACPost(t, h, userID, wsID, "OWNER", `{"mcp_url":"https://issuer.test/mcp","mcp_server_id":"srv-elsewhere"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("auto-connect with an unknown server: %d %s, want 400", rr.Code, rr.Body.String())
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
