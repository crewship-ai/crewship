package api

import (
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	composioconfig "github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// After an upgrade no agent and no routine reaches Composio through the server's
// key, with the MCP gateway on or off. An app works again only when a manager
// connects it, and then with the workspace's own key.
func TestComposioUpgrade_RunsUseOnlyTheWorkspacesOwnKey(t *testing.T) {
	armTestEncryptionKey(t)
	t.Setenv("COMPOSIO_API_KEY", "")
	opened, err := database.Open("file:" + filepath.Join(t.TempDir(), "rc5.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	db, quiet := opened.DB, slog.New(slog.DiscardHandler)
	if err := database.MigrateBefore(t.Context(), db, quiet, "composio_own_keys"); err != nil {
		t.Fatal(err)
	}
	seal := func(key string) string {
		enc, err := encryption.Encrypt(key)
		if err != nil {
			t.Fatal(err)
		}
		return enc
	}
	mustExec(t, db, `INSERT INTO users (id, email) VALUES ('u', 'u@example.test')`)
	// Each workspace has an agent with an app of its own and one that only has
	// the default connector.
	for ws, label := range map[string]any{"own": "", "shared": nil} {
		mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?1, ?1, ?1)`, ws)
		mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-' || ?1, ?1, 'u', 'OWNER')`, ws)
		mustExec(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-' || ?1, ?1, 'C', 'c')`, ws)
		for _, agent := range []string{"app", "default"} {
			mustExec(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES (?1 || '-' || ?2, ?2, 'crew-' || ?2, ?1, ?1)`, agent, ws)
		}
		mustExec(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, created_by) VALUES ('k-' || ?1, ?1, ?2, ?3, 'API_KEY', 'CUSTOM', 'WORKSPACE', 'u')`,
			ws, composioManagedKeyName, seal("ak_"+ws))
		mustExec(t, db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, icon, default_access, created_at) VALUES ('s-' || ?1, ?1, 'composio-app-' || ?1 || '-gmail', 'Composio: gmail · Full', 'streamable-http', 'https://mcp.example.test/x', 'composio', 'bound-only', '2026-01-02T00:00:00Z')`, ws)
		mustExec(t, db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, cred_header, credential_approved_by, created_at) VALUES ('b-' || ?1, 'app-' || ?1, 's-' || ?1, 'workspace', 'k-' || ?1, 'api_key', 'x-api-key', 'u', '2026-01-02T00:00:00Z')`, ws)
		mustExec(t, db, `INSERT INTO composio_settings (workspace_id, encrypted_api_key, label, default_user_id, default_mcp_server_id, updated_at) VALUES (?, ?, ?, 'person', 'srv', '2026-01-01T00:00:00Z')`, ws, seal("ak_"+ws), label)
	}

	// what an agent of the workspace gets: "server=key" of each Composio server.
	config := func(ws, agent string, gateway bool) string {
		h := covCfgHandler(db)
		h.SetComposioDefaultConnector(true, "https://composio.example.test")
		h.SetMCPGatewayV1(gateway)
		req := httptest.NewRequest("GET", "/", nil)
		d, status := h.loadAgentData(req, agent+"-"+ws)
		if d == nil {
			t.Fatalf("agent %s-%s: %v", agent, ws, status)
		}
		var got []string
		for _, s := range h.resolveAgentMCPServers(req, d, agent+"-"+ws) {
			got = append(got, s.Name+"="+s.CredToken)
		}
		if gateway {
			servers, refused, err := h.resolveMCPGatewayServers(req, ws, "crew-"+ws, agent+"-"+ws)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range servers {
				got = append(got, "gateway:"+s.Name)
			}
			for _, r := range refused {
				got = append(got, "refused:"+r.Name)
			}
		}
		return strings.Join(got, " ")
	}
	integrations := func(ws string) int {
		got, err := pipeline.CrewIntegrations(t.Context(), db, ws, "crew-"+ws)
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if err := database.Migrate(t.Context(), db, quiet); err != nil {
		t.Fatal(err)
	}

	for _, ws := range []string{"own", "shared"} {
		for _, agent := range []string{"app", "default"} {
			for _, gateway := range []bool{false, true} {
				if got := config(ws, agent, gateway); got != "" {
					t.Errorf("%s/%s (gateway %t) still gets %q", ws, agent, gateway, got)
				}
			}
		}
		if n := integrations(ws); n != 0 {
			t.Errorf("routines see %d integrations in %s, want none", n, ws)
		}
	}

	c := &composioServerKeyRig{}
	front := httptest.NewServer(fakeComposioAPI(t,
		`{"items":[{"id":"ac_gm","name":"gmail-x","status":"ENABLED","toolkit":{"slug":"gmail"}}]}`,
		`{"items":[{"id":"ca_1","user_id":"person","status":"ACTIVE","toolkit":{"slug":"gmail"}}]}`).Config.Handler)
	t.Cleanup(front.Close)
	c.h = NewComposioHandler(db, quiet, &composioconfig.ComposioConfig{Enabled: true, BaseURL: front.URL})
	bind := composioRoute{"bind", "POST", `{"user_id":"person","apps":[{"toolkit":"gmail"}]}`, map[string]string{"agentId": "app-own"}, c.h.BindAgent}
	if rr := c.do(bind, "u", "own"); rr.Code != 200 {
		t.Fatalf("connect again: %d %s", rr.Code, rr.Body)
	}
	if got := config("own", "app", false); got != "composio-app-own-gmail=ak_own" {
		t.Errorf("connected again: %q", got)
	}
	if got := config("own", "default", false); got != "" {
		t.Errorf("the other agent got %q", got)
	}
}
