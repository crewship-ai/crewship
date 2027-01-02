package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Integration env_json / config_json / config_override_json values are
// returned only to OWNER / ADMIN (canRole "manage", the gate on PATCH and
// DELETE). MANAGER, MEMBER and VIEWER get the keys with every value replaced.

const (
	integSecretEnv    = "sk-env-secret-value"
	integSecretHeader = "Bearer header-secret-value"
	integSecretOvr    = "override-secret-value"
)

func seedSecretIntegrations(t *testing.T, h *IntegrationHandler, wsID string) (wsServerID, crewServerID string) {
	t.Helper()
	db := h.db
	seedCrew(t, db, "crew-sec", wsID, "Sec", "sec")
	seedAgent(t, db, "agent-sec", wsID, "crew-sec", "Sec Agent", "sec-agent")
	env := `{"API_KEY":"` + integSecretEnv + `"}`
	cfg := `{"headers":{"Authorization":"` + integSecretHeader + `"}}`
	wsServerID, crewServerID = "ws-srv-sec", "crew-srv-sec"
	if _, err := db.Exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, env_json, config_json, enabled, default_access, created_at, updated_at)
		VALUES (?, ?, 'ws-sec', 'WS Sec', 'streamable-http', 'https://mcp.example.com', ?, ?, 1, 'all', datetime('now'), datetime('now'))`,
		wsServerID, wsID, env, cfg); err != nil {
		t.Fatalf("seed workspace server: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO crew_mcp_servers (id, crew_id, name, display_name, transport, command, env_json, config_json, enabled, default_access, created_at, updated_at)
		VALUES (?, 'crew-sec', 'crew-sec', 'Crew Sec', 'stdio', 'npx', ?, ?, 1, 'all', datetime('now'), datetime('now'))`,
		crewServerID, env, cfg); err != nil {
		t.Fatalf("seed crew server: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, enabled, config_override_json, created_at)
		VALUES ('bind-sec', 'agent-sec', ?, 'workspace', 1, ?, datetime('now'))`,
		wsServerID, `{"headers":{"X-Key":"`+integSecretOvr+`"}}`); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	return wsServerID, crewServerID
}

func TestIntegrationSecrets_RedactedBelowManage(t *testing.T) {
	_, h, wsID, _ := setupIntegrationTest(t)
	wsServerID, _ := seedSecretIntegrations(t, h, wsID)

	type call struct {
		name string
		path string
		run  func(http.ResponseWriter, *http.Request)
		vars map[string]string
	}
	calls := []call{
		{"list workspace", "/api/v1/integrations", h.ListWorkspaceIntegrations, nil},
		{"get workspace", "/api/v1/integrations/" + wsServerID, h.GetWorkspaceIntegration, map[string]string{"integrationId": wsServerID}},
		{"list all crews", "/api/v1/integrations/crews", h.ListAllCrewIntegrations, nil},
		{"list crew", "/api/v1/crews/crew-sec/integrations", h.ListCrewIntegrations, map[string]string{"crewId": "crew-sec"}},
		{"resolved", "/api/v1/agents/agent-sec/integrations/resolved", h.ResolveAgentIntegrations, map[string]string{"agentId": "agent-sec"}},
		{"bindings", "/api/v1/agents/agent-sec/integrations", h.ListAgentBindings, map[string]string{"agentId": "agent-sec"}},
	}
	secrets := []string{integSecretEnv, "header-secret-value", integSecretOvr}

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
				leaked := false
				for _, s := range secrets {
					if strings.Contains(body, s) {
						leaked = true
					}
				}
				if privileged {
					// Unchanged for the managing role: the real values
					// (config_override only appears on the binding route
					// and on resolve, where it replaces config_json).
					if !leaked {
						t.Fatalf("%s must still receive secret values, body = %s", role, body)
					}
					if strings.Contains(body, integrationSecretRedacted) {
						t.Fatalf("%s must not receive placeholders, body = %s", role, body)
					}
					return
				}
				if leaked {
					t.Fatalf("%s received a secret value: %s", role, body)
				}
				if !strings.Contains(body, integrationSecretRedacted) {
					t.Fatalf("%s should see the redaction placeholder, body = %s", role, body)
				}
			})
		}
	}
}

func TestIntegrationSecrets_KeysKeptForUI(t *testing.T) {
	_, h, wsID, _ := setupIntegrationTest(t)
	wsServerID, _ := seedSecretIntegrations(t, h, wsID)

	req := makeReq(t, "GET", "/api/v1/integrations/"+wsServerID, nil, wsID, "MEMBER")
	req.SetPathValue("integrationId", wsServerID)
	rr := httptest.NewRecorder()
	h.GetWorkspaceIntegration(rr, req)
	var got workspaceMCPServerResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.EnvJSON == nil || *got.EnvJSON != `{"API_KEY":"[redacted]"}` {
		t.Fatalf("env_json = %v", got.EnvJSON)
	}
	if got.ConfigJSON == nil || *got.ConfigJSON != `{"headers":{"Authorization":"[redacted]"}}` {
		t.Fatalf("config_json = %v", got.ConfigJSON)
	}
}

func TestIntegrationSecrets_PlaceholderRefusedOnWrite(t *testing.T) {
	_, h, wsID, _ := setupIntegrationTest(t)
	wsServerID, crewServerID := seedSecretIntegrations(t, h, wsID)
	placeholder := `{"API_KEY":"[redacted]"}`

	cases := []struct {
		name string
		run  func(http.ResponseWriter, *http.Request)
		path string
		body map[string]any
		vars map[string]string
	}{
		{"create workspace", h.CreateWorkspaceIntegration, "/api/v1/integrations",
			map[string]any{"name": "x", "transport": "stdio", "command": "npx", "env_json": placeholder}, nil},
		{"update workspace", h.UpdateWorkspaceIntegration, "/api/v1/integrations/" + wsServerID,
			map[string]any{"env_json": placeholder}, map[string]string{"integrationId": wsServerID}},
		{"create crew", h.CreateCrewIntegration, "/api/v1/crews/crew-sec/integrations",
			map[string]any{"name": "y", "transport": "stdio", "command": "npx", "config_json": `{"headers":{"A":"[redacted]"}}`}, map[string]string{"crewId": "crew-sec"}},
		{"update crew", h.UpdateCrewIntegration, "/api/v1/crews/crew-sec/integrations/" + crewServerID,
			map[string]any{"env_json": placeholder}, map[string]string{"crewId": "crew-sec", "integrationId": crewServerID}},
		{"update binding", h.UpdateAgentBinding, "/api/v1/agents/agent-sec/integrations/bind-sec",
			map[string]any{"config_override_json": placeholder}, map[string]string{"agentId": "agent-sec", "integrationId": "bind-sec"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := makeReq(t, "POST", c.path, c.body, wsID, "OWNER")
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

	// The stored secret survived.
	var env string
	if err := h.db.QueryRow(`SELECT env_json FROM workspace_mcp_servers WHERE id = ?`, wsServerID).Scan(&env); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(env, integSecretEnv) {
		t.Fatalf("stored env_json changed: %s", env)
	}
}

func TestRedactIntegrationJSON(t *testing.T) {
	cases := map[string]struct {
		in   *string
		want *string
	}{
		"nil":         {nil, nil},
		"empty":       {integSecretStr(""), integSecretStr("")},
		"empty obj":   {integSecretStr("{}"), integSecretStr("{}")},
		"nested":      {integSecretStr(`{"a":{"b":["x",1,true,null]}}`), integSecretStr(`{"a":{"b":["[redacted]","[redacted]","[redacted]",null]}}`)},
		"unparseable": {integSecretStr(`{"a":`), nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := redactIntegrationJSON(tc.in)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("got %v want %v", integSecretDeref(got), integSecretDeref(tc.want))
			}
		})
	}
}

func integSecretStr(s string) *string { return &s }

func integSecretDeref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}
