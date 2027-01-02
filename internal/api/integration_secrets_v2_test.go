package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Remaining secret redaction (credentials PRD 1.0, follow-up to wave 0a):
// args_json and endpoint URLs of MCP servers, the crew and agent
// mcp_config_json blobs, and ENDPOINT_URL credentials' base URLs are returned
// verbatim only to OWNER / ADMIN; writes carrying the placeholder are refused.

const (
	argSecret      = "sk-arg-placeholder-0123456789"
	urlQuerySecret = "querysecret0123456789"
	urlUserSecret  = "userpass-secret"
	urlPathSecret  = "placeholder0path1segment2token3"
	blobEnvSecret  = "blob-env-secret-value"
	blobHdrSecret  = "blob-header-secret-value"
)

var secretEndpoint = "https://bot:" + urlUserSecret + "@mcp.example.com/mcp/" + urlPathSecret + "/sse?api_key=" + urlQuerySecret + "&v=1"

func seedArgsAndEndpointSecrets(t *testing.T, h *IntegrationHandler, wsID string) (wsServerID, crewServerID string) {
	t.Helper()
	wsServerID, crewServerID = seedSecretIntegrations(t, h, wsID)
	args := `["--api-key","` + argSecret + `"]`
	execOrFatal(t, h.db, `UPDATE workspace_mcp_servers SET endpoint = ?, args_json = ? WHERE id = ?`, secretEndpoint, args, wsServerID)
	execOrFatal(t, h.db, `UPDATE crew_mcp_servers SET endpoint = ?, args_json = ? WHERE id = ?`, secretEndpoint, args, crewServerID)
	return wsServerID, crewServerID
}

// Every read route that returns an MCP server row hides args and URL secrets
// from MANAGER, MEMBER and VIEWER, and returns them unchanged to ADMIN/OWNER.
func TestIntegrationSecrets_ArgsAndEndpointRedactedBelowManage(t *testing.T) {
	_, h, wsID, _ := setupIntegrationTest(t)
	wsServerID, _ := seedArgsAndEndpointSecrets(t, h, wsID)

	calls := []struct {
		name string
		path string
		run  func(http.ResponseWriter, *http.Request)
		vars map[string]string
	}{
		{"list workspace", "/api/v1/integrations", h.ListWorkspaceIntegrations, nil},
		{"get workspace", "/api/v1/integrations/" + wsServerID, h.GetWorkspaceIntegration, map[string]string{"integrationId": wsServerID}},
		{"list all crews", "/api/v1/integrations/crews", h.ListAllCrewIntegrations, nil},
		{"list crew", "/api/v1/crews/crew-sec/integrations", h.ListCrewIntegrations, map[string]string{"crewId": "crew-sec"}},
		{"resolved", "/api/v1/agents/agent-sec/integrations/resolved", h.ResolveAgentIntegrations, map[string]string{"agentId": "agent-sec"}},
	}
	secrets := []string{argSecret, urlQuerySecret, urlUserSecret, urlPathSecret}
	for _, role := range []string{"VIEWER", "MEMBER", "MANAGER", "ADMIN", "OWNER"} {
		privileged := role == "ADMIN" || role == "OWNER"
		for _, c := range calls {
			t.Run(role+"/"+c.name, func(t *testing.T) {
				req := makeReq(t, "GET", c.path, nil, wsID, role)
				for k, v := range c.vars {
					req.SetPathValue(k, v)
				}
				rr := httptest.NewRecorder()
				c.run(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
				}
				body := rr.Body.String()
				for _, s := range secrets {
					if privileged && !strings.Contains(body, s) {
						t.Fatalf("%s must still receive %q, body = %s", role, s, body)
					}
					if !privileged && strings.Contains(body, s) {
						t.Fatalf("%s received secret %q: %s", role, s, body)
					}
				}
				if !privileged && !strings.Contains(body, "mcp.example.com") {
					t.Fatalf("%s must still see where the endpoint points: %s", role, body)
				}
			})
		}
	}
}

func TestRedactEndpointURL(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"plain https unchanged":     {"https://mcp.example.com/mcp", "https://mcp.example.com/mcp"},
		"port and path kept":        {"http://10.0.0.5:8080/v1/sse", "http://10.0.0.5:8080/v1/sse"},
		"userinfo":                  {"https://user:pw@mcp.example.com/x", "https://[redacted]@mcp.example.com/x"},
		"query values keep keys":    {"https://h.example/x?api_key=abc&v=1", "https://h.example/x?api_key=[redacted]&v=[redacted]"},
		"token path segment":        {"https://actions.zapier.com/mcp/" + urlPathSecret + "/sse", "https://actions.zapier.com/mcp/[redacted]/sse"},
		"prefixed short token":      {"https://h.example/hook/ghp_abcdefgh12", "https://h.example/hook/[redacted]"},
		"readable path kept":        {"https://h.example/api/v1/mcp-server/stream", "https://h.example/api/v1/mcp-server/stream"},
		"fragment":                  {"https://h.example/x#token=abc", "https://h.example/x#[redacted]"},
		"not a URL withheld":        {"bot:secret", "[redacted]"},
		"empty":                     {"", ""},
		"uuid-like segment is kept": {"https://h.example/servers/1234", "https://h.example/servers/1234"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := tc.in
			got := redactEndpointURL(&in)
			if got == nil || *got != tc.want {
				t.Fatalf("redactEndpointURL(%q) = %v, want %q", tc.in, integSecretDeref(got), tc.want)
			}
		})
	}
	if redactEndpointURL(nil) != nil {
		t.Fatal("nil must stay nil")
	}
}

// A placeholder read by a non-admin cannot be written back over the real
// args or endpoint (create and update, workspace and crew).
func TestIntegrationSecrets_ArgsEndpointPlaceholderRefusedOnWrite(t *testing.T) {
	_, h, wsID, _ := setupIntegrationTest(t)
	wsServerID, crewServerID := seedArgsAndEndpointSecrets(t, h, wsID)
	redactedArgs := `["--api-key","[redacted]"]`
	redactedURL := "https://mcp.example.com/mcp/[redacted]/sse"
	encodedURL := "https://mcp.example.com/mcp?k=%5Bredacted%5D"

	cases := []struct {
		name string
		run  func(http.ResponseWriter, *http.Request)
		body map[string]any
		vars map[string]string
	}{
		{"create workspace args", h.CreateWorkspaceIntegration, map[string]any{"name": "x", "transport": "stdio", "command": "npx", "args_json": redactedArgs}, nil},
		{"create workspace endpoint", h.CreateWorkspaceIntegration, map[string]any{"name": "x2", "transport": "streamable-http", "endpoint": redactedURL}, nil},
		{"update workspace args", h.UpdateWorkspaceIntegration, map[string]any{"args_json": redactedArgs}, map[string]string{"integrationId": wsServerID}},
		{"update workspace endpoint", h.UpdateWorkspaceIntegration, map[string]any{"endpoint": redactedURL}, map[string]string{"integrationId": wsServerID}},
		{"update workspace encoded endpoint", h.UpdateWorkspaceIntegration, map[string]any{"endpoint": encodedURL}, map[string]string{"integrationId": wsServerID}},
		{"create crew args", h.CreateCrewIntegration, map[string]any{"name": "y", "transport": "stdio", "command": "npx", "args_json": redactedArgs}, map[string]string{"crewId": "crew-sec"}},
		{"update crew endpoint", h.UpdateCrewIntegration, map[string]any{"endpoint": redactedURL}, map[string]string{"crewId": "crew-sec", "integrationId": crewServerID}},
		{"update crew args", h.UpdateCrewIntegration, map[string]any{"args_json": redactedArgs}, map[string]string{"crewId": "crew-sec", "integrationId": crewServerID}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := makeReq(t, "POST", "/x", c.body, wsID, "OWNER")
			for k, v := range c.vars {
				req.SetPathValue(k, v)
			}
			rr := httptest.NewRecorder()
			c.run(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body = %s", rr.Code, rr.Body.String())
			}
		})
	}
	for _, tbl := range []string{"workspace_mcp_servers", "crew_mcp_servers"} {
		var endpoint, args string
		if err := h.db.QueryRow(`SELECT endpoint, args_json FROM `+tbl+` WHERE endpoint = ?`, secretEndpoint).Scan(&endpoint, &args); err != nil {
			t.Fatalf("%s: stored secret endpoint changed: %v", tbl, err)
		}
		if !strings.Contains(args, argSecret) {
			t.Fatalf("%s: stored args changed: %s", tbl, args)
		}
	}
}

// --- crew and agent mcp_config_json ---

const secretMCPBlob = `{"mcpServers":{"gh":{"command":"npx","args":["-y","srv"],"env":{"GH_TOKEN":"` + blobEnvSecret + `"},"headers":{"Authorization":"Bearer ` + blobHdrSecret + `"}}}}`

type blobRig struct {
	r                                           *Router
	owner, admin, manager, member, viewer, wsID string
}

func seedBlobRig(t *testing.T) blobRig {
	t.Helper()
	db := setupTestDB(t)
	ownerID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, ownerID)
	seedCrew(t, db, "blob-crew", wsID, "Blob", "blob")
	seedAgent(t, db, "blob-agent", wsID, "blob-crew", "Blob Agent", "blob-agent")
	execOrFatal(t, db, `UPDATE crews SET mcp_config_json = ? WHERE id = 'blob-crew'`, secretMCPBlob)
	execOrFatal(t, db, `UPDATE agents SET mcp_config_json = ? WHERE id = 'blob-agent'`, secretMCPBlob)
	rig := blobRig{wsID: wsID}
	rig.owner = mintTokenFor(t, db, ownerID, "blobowner0000000000000000")
	rig.admin = seedRoleMemberToken(t, db, wsID, "blob-admin", "ADMIN", "blobadmin0000000000000000")
	rig.manager = seedRoleMemberToken(t, db, wsID, "blob-manager", "MANAGER", "blobmanager00000000000000")
	rig.member = seedRoleMemberToken(t, db, wsID, "blob-member", "MEMBER", "blobmember000000000000000")
	rig.viewer = seedRoleMemberToken(t, db, wsID, "blob-viewer", "VIEWER", "blobviewer000000000000000")
	for _, u := range []string{"blob-manager", "blob-member", "blob-viewer"} {
		execOrFatal(t, db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES (?, 'blob-crew', ?)`, "cm-"+u, u)
	}
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	rig.r = r
	return rig
}

// GET /crews, GET /crews/{id}, GET /agents and GET /agents/{id} return the
// mcp_config_json values only to OWNER / ADMIN; others see the structure
// (server names, keys) with values replaced.
func TestMCPConfigBlob_RedactedBelowManage(t *testing.T) {
	rig := seedBlobRig(t)
	paths := []string{"/api/v1/crews", "/api/v1/crews/blob-crew", "/api/v1/agents", "/api/v1/agents/blob-agent"}
	for role, tok := range map[string]string{"OWNER": rig.owner, "ADMIN": rig.admin, "MANAGER": rig.manager, "MEMBER": rig.member, "VIEWER": rig.viewer} {
		privileged := role == "OWNER" || role == "ADMIN"
		for _, p := range paths {
			t.Run(role+p, func(t *testing.T) {
				res := hostsReq(t, rig.r, "GET", tok, p, "")
				if res.code != http.StatusOK {
					t.Fatalf("status %d: %s", res.code, res.body)
				}
				if !strings.Contains(res.body, "mcp_config_json") {
					t.Fatalf("no mcp_config_json in %s", res.body)
				}
				leaked := strings.Contains(res.body, blobEnvSecret) || strings.Contains(res.body, blobHdrSecret)
				if privileged != leaked {
					t.Fatalf("%s: secret visible = %v, want %v (%s)", role, leaked, privileged, res.body)
				}
				if !privileged && (!strings.Contains(res.body, `GH_TOKEN`) || !strings.Contains(res.body, integrationSecretRedacted)) {
					t.Fatalf("%s must keep the keys and see the placeholder: %s", role, res.body)
				}
			})
		}
	}
}

// The crew PATCH response is redacted for a role below ADMIN that may update
// the crew, and the placeholder is refused when written back to a crew or an
// agent.
func TestMCPConfigBlob_PlaceholderRefusedOnWrite(t *testing.T) {
	rig := seedBlobRig(t)
	redacted := `{"mcpServers":{"gh":{"command":"npx","env":{"GH_TOKEN":"[redacted]"}}}}`
	body := `{"mcp_config_json":` + jsonQuote(redacted) + `}`
	for _, p := range []string{"/api/v1/crews/blob-crew", "/api/v1/agents/blob-agent"} {
		res := hostsReq(t, rig.r, "PATCH", rig.owner, p, body)
		if res.code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400 (%s)", p, res.code, res.body)
		}
	}
	for _, tbl := range []string{"crews", "agents"} {
		var stored string
		if err := rig.r.db.QueryRow(`SELECT mcp_config_json FROM ` + tbl + ` WHERE id LIKE 'blob-%'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != secretMCPBlob {
			t.Fatalf("%s mcp_config_json changed: %s", tbl, stored)
		}
	}

	// An unrelated crew edit by an ADMIN still answers with the real blob.
	res := hostsReq(t, rig.r, "PATCH", rig.admin, "/api/v1/crews/blob-crew", `{"description":"x"}`)
	if res.code != http.StatusOK || !strings.Contains(res.body, blobEnvSecret) {
		t.Fatalf("admin crew PATCH: %d %s", res.code, res.body)
	}
}

// ENDPOINT_URL credentials echo their base URL; a token pasted into that URL
// is hidden from roles below ADMIN on list and get.
func TestCredentialEndpointURL_RedactedBelowManage(t *testing.T) {
	db := setupTestDB(t)
	ensureEncryptionKey(t)
	ownerID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, ownerID)
	seedCredentialEnc(t, db, wsID, ownerID, "c-ep", "LOCAL_MODEL", "https://u:"+urlUserSecret+"@llm.example.com/v1?key="+urlQuerySecret)
	execOrFatal(t, db, `UPDATE credentials SET type = 'ENDPOINT_URL', provider = 'OPENAI_COMPAT' WHERE id = 'c-ep'`)
	owner := mintTokenFor(t, db, ownerID, "epowner00000000000000000")
	manager := seedRoleMemberToken(t, db, wsID, "ep-manager", "MANAGER", "epmanager000000000000000")
	member := seedRoleMemberToken(t, db, wsID, "ep-member", "MEMBER", "epmember0000000000000000")
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/v1/credentials", "/api/v1/credentials?paginate=true", "/api/v1/credentials/c-ep"} {
		res := queryReq(t, r, owner, p)
		if res.code != 200 || !strings.Contains(res.body, urlQuerySecret) {
			t.Fatalf("owner %s: %d, want the real URL (%s)", p, res.code, res.body)
		}
		for name, tok := range map[string]string{"manager": manager, "member": member} {
			res := queryReq(t, r, tok, p)
			if res.code != 200 {
				t.Fatalf("%s %s: %d", name, p, res.code)
			}
			if strings.Contains(res.body, urlQuerySecret) || strings.Contains(res.body, urlUserSecret) {
				t.Fatalf("%s %s leaks the URL secret: %s", name, p, res.body)
			}
			if !strings.Contains(res.body, "llm.example.com") {
				t.Fatalf("%s %s must still see the host: %s", name, p, res.body)
			}
		}
	}
}
