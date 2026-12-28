package api

import (
	"database/sql"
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
	db, quiet, seal := rc5ComposioDB(t)
	// Each workspace has an agent with an app of its own and one that only has
	// the default connector.
	for ws, label := range map[string]any{"own": "", "shared": nil} {
		seedRC5Workspace(t, db, ws, seal("ak_"+ws), true)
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

	var legacy string
	if err := db.QueryRow("SELECT managed_credential_id FROM composio_settings WHERE workspace_id='own'").Scan(&legacy); err != nil || legacy != "k-own" {
		t.Fatal("the upgrade lost the managed credential link")
	}
	c := localUpgradeRig(t, db, quiet)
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

	save := composioRoute{"replace", "PUT", `{"api_key":"replacement"}`, nil, c.h.UpsertSettings}
	remove := composioRoute{"remove", "DELETE", "", nil, c.h.DeleteSettings}
	for _, route := range []composioRoute{save, remove} {
		var id string
		if err := db.QueryRow("SELECT managed_credential_id FROM composio_settings WHERE workspace_id='own'").Scan(&id); err != nil {
			t.Fatal(err)
		}
		if rr := c.do(route, "u", "own"); rr.Code != 200 {
			t.Fatalf("%s: %d", route.name, rr.Code)
		}
		for _, gateway := range []bool{false, true} {
			if config("own", "app", gateway) != "" {
				t.Fatalf("%s left app access (gateway %t)", route.name, gateway)
			}
		}
		var cleared bool
		if err := db.QueryRow("SELECT deleted_at IS NOT NULL AND encrypted_value='' FROM credentials WHERE id=?", id).Scan(&cleared); err != nil || !cleared || integrations("own") != 0 {
			t.Fatalf("%s left a credential or integration: %v", route.name, err)
		}
		if route.name == "replace" {
			if rr := c.do(bind, "u", "own"); rr.Code != 200 || config("own", "app", false) != "composio-app-own-gmail=replacement" {
				t.Fatalf("reconnect: %d", rr.Code)
			}
		} else if rr := c.do(save, "u", "own"); rr.Code != 200 || config("own", "app", false) != "" {
			t.Fatal("saving a key revived a disconnected app or failed")
		}
	}
}

func rc5ComposioDB(t *testing.T) (*sql.DB, *slog.Logger, func(string) string) {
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
	return db, quiet, seal
}

func seedRC5Workspace(t *testing.T, db *sql.DB, ws, enc string, bound bool) {
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?1, ?1, ?1)`, ws)
	mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-' || ?1, ?1, 'u', 'OWNER')`, ws)
	mustExec(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-' || ?1, ?1, 'C', 'c')`, ws)
	for _, agent := range []string{"app", "default"} {
		mustExec(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES (?1 || '-' || ?2, ?2, 'crew-' || ?2, ?1, ?1)`, agent, ws)
	}
	mustExec(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, created_by) VALUES ('k-' || ?1, ?1, ?2, ?3, 'API_KEY', 'CUSTOM', 'WORKSPACE', 'u')`,
		ws, composioManagedKeyName, enc)
	if bound {
		mustExec(t, db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, icon, default_access, created_at) VALUES ('s-' || ?1, ?1, 'composio-app-' || ?1 || '-gmail', 'Composio: gmail · Full', 'streamable-http', 'https://mcp.example.test/x', 'composio', 'bound-only', '2026-01-02T00:00:00Z')`, ws)
		mustExec(t, db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, cred_header, credential_approved_by, created_at) VALUES ('b-' || ?1, 'app-' || ?1, 's-' || ?1, 'workspace', 'k-' || ?1, 'api_key', 'x-api-key', 'u', '2026-01-02T00:00:00Z')`, ws)
	}
}

func localUpgradeRig(t *testing.T, db *sql.DB, quiet *slog.Logger) *composioServerKeyRig {
	c := &composioServerKeyRig{}
	front := httptest.NewServer(fakeComposioAPI(t,
		`{"items":[{"id":"ac_gm","name":"gmail-x","status":"ENABLED","toolkit":{"slug":"gmail"}}]}`,
		`{"items":[{"id":"ca_1","user_id":"person","status":"ACTIVE","toolkit":{"slug":"gmail"}}]}`).Config.Handler)
	t.Cleanup(front.Close)
	c.h = NewComposioHandler(db, quiet, &composioconfig.ComposioConfig{Enabled: true, BaseURL: front.URL})
	return c
}

func TestComposioUpgrade_ServerKeyRecovery(t *testing.T) {
	db, quiet, seal := rc5ComposioDB(t)
	t.Setenv("COMPOSIO_API_KEY", "fixture-server")
	cases := []string{"no-settings", "foreign-settings", "default-only", "nothing-left", "manual"}
	manual := seal("fixture-personal")
	for _, ws := range cases {
		enc := seal("fixture-server")
		if ws == "manual" {
			enc = manual
		}
		seedRC5Workspace(t, db, ws, enc, ws == "no-settings" || ws == "foreign-settings")
		switch ws {
		case "foreign-settings":
			mustExec(t, db, `INSERT INTO composio_settings(workspace_id,encrypted_api_key,label) VALUES(?,?,NULL)`, ws, seal("fixture-foreign"))
		case "default-only":
			mustExec(t, db, `INSERT INTO composio_settings(workspace_id,encrypted_api_key,label,default_user_id,default_mcp_server_id) VALUES(?,?,NULL,'person','srv')`, ws, seal("fixture-server"))
		case "manual":
			mustExec(t, db, `INSERT INTO credential_audit(id,credential_id,workspace_id,event_type,metadata_json) VALUES('audit','k-manual','manual','CREATED','{}')`)
			mustExec(t, db, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant','default-manual','k-manual','OTHER')`)
		}
	}
	if err := database.Migrate(t.Context(), db, quiet); err != nil {
		t.Fatal(err)
	}
	c := localUpgradeRig(t, db, quiet)
	for _, ws := range cases {
		t.Run(ws, func(t *testing.T) {
			save := composioRoute{"save", "PUT", `{"api_key":"fixture-new"}`, nil, c.h.UpsertSettings}
			rr := c.do(save, "u", ws)
			if ws == "manual" {
				if rr.Code != 409 || !strings.Contains(rr.Body.String(), "Credentials") {
					t.Errorf("want actionable conflict, got %d", rr.Code)
				}
				var intact bool
				if err := db.QueryRow(`SELECT name=? AND encrypted_value=? AND status='ACTIVE' AND deleted_at IS NULL
 AND EXISTS(SELECT 1 FROM agent_credentials WHERE credential_id='k-manual' AND agent_id='default-manual')
 AND NOT EXISTS(SELECT 1 FROM composio_settings WHERE workspace_id='manual')
 FROM credentials WHERE id='k-manual'`, composioManagedKeyName, manual).Scan(&intact); err != nil || !intact {
					t.Error("manual secret or assignment changed")
				}
				return
			}
			if rr.Code != 200 {
				t.Fatalf("save: got %d, want 200", rr.Code)
			}
			bind := composioRoute{"bind", "POST", `{"user_id":"person","apps":[{"toolkit":"gmail"}]}`, map[string]string{"agentId": "app-" + ws}, c.h.BindAgent}
			if rr := c.do(bind, "u", ws); rr.Code != 200 {
				t.Fatalf("bind: got %d, want 200", rr.Code)
			}
			var retired bool
			if err := db.QueryRow(`SELECT status='REVOKED' AND name='composio-managed-key [retired:'||id||']' AND id<>(SELECT managed_credential_id FROM composio_settings WHERE workspace_id=?) FROM credentials WHERE id=?`, ws, "k-"+ws).Scan(&retired); err != nil || !retired {
				t.Error("legacy copy was not retired")
			}
		})
	}
}

func TestComposioManagedCopyLegacyServerName(t *testing.T) {
	c := newComposioServerKeyRig(t)
	c.save(t, "wa", "fixture-own", "")
	bind := composioRoute{"bind", "POST", `{"user_id":"person","apps":[{"toolkit":"gmail"}]}`, map[string]string{"agentId": "ag-wa"}, c.h.BindAgent}
	if rr := c.do(bind, "own-wa", "wa"); rr.Code != 200 {
		t.Fatalf("bind: %d", rr.Code)
	}
	for _, name := range []string{"composio-ag-wa", "composio-ag-wa2"} {
		mustExec(t, c.h.db, `UPDATE workspace_mcp_servers SET name=? WHERE workspace_id='wa' AND icon='composio'`, name)
		id, err := composioCopyID(t.Context(), c.h.db, "wa")
		if name == "composio-ag-wa" {
			if err != nil || id == "" {
				t.Fatal("old single-server binding rejected")
			}
		} else if err != errComposioCopyConflict {
			t.Fatal("accepted another agent's server")
		}
	}
}
