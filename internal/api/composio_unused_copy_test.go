package api

import (
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"

	composioconfig "github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// The released version leaves the copy of the key behind when the last app is
// removed. A workspace with its own key can still connect an app and save a key
// after the upgrade.
func TestComposioUpgrade_OwnKeyWithACopyNothingUses(t *testing.T) {
	for name, server := range map[string]string{"no app left": "", "app from before one row per app": "composio-ag", "app": "composio-ag-gmail"} {
		for _, action := range []string{"connect", "replace the key"} {
			t.Run(name+"/"+action, func(t *testing.T) {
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
				seal := func() string {
					enc, err := encryption.Encrypt("ak_own")
					if err != nil {
						t.Fatal(err)
					}
					return enc
				}
				mustExec(t, db, `INSERT INTO users (id, email) VALUES ('u', 'u@example.test')`)
				mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('w', 'w', 'w')`)
				mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m', 'w', 'u', 'OWNER')`)
				mustExec(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('c', 'w', 'C', 'c')`)
				mustExec(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('ag', 'w', 'c', 'A', 'a')`)
				mustExec(t, db, `INSERT INTO composio_settings (workspace_id, encrypted_api_key, label) VALUES ('w', ?, '')`, seal())
				mustExec(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, created_by) VALUES ('k', 'w', ?, ?, 'API_KEY', 'CUSTOM', 'WORKSPACE', 'u')`, composioManagedKeyName, seal())
				if server != "" {
					mustExec(t, db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, icon, default_access) VALUES ('s', 'w', ?, 'Composio', 'streamable-http', 'https://mcp.example.test/srv?user_id=person', 'composio', 'bound-only')`, server)
					mustExec(t, db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, cred_header, credential_approved_by) VALUES ('b', 'ag', 's', 'workspace', 'k', 'api_key', 'x-api-key', 'u')`)
				}
				if err := database.Migrate(t.Context(), db, quiet); err != nil {
					t.Fatal(err)
				}
				c := &composioServerKeyRig{}
				front := httptest.NewServer(fakeComposioAPI(t,
					`{"items":[{"id":"ac_gm","name":"gmail-x","status":"ENABLED","toolkit":{"slug":"gmail"}}]}`,
					`{"items":[{"id":"ca_1","user_id":"person","status":"ACTIVE","toolkit":{"slug":"gmail"}}]}`).Config.Handler)
				t.Cleanup(front.Close)
				c.h = NewComposioHandler(db, quiet, &composioconfig.ComposioConfig{Enabled: true, BaseURL: front.URL})
				route := composioRoute{"bind", "POST", `{"user_id":"person","apps":[{"toolkit":"gmail"}]}`, map[string]string{"agentId": "ag"}, c.h.BindAgent}
				if action != "connect" {
					route = composioRoute{"replace", "PUT", `{"api_key":"replacement"}`, nil, c.h.UpsertSettings}
				}
				if rr := c.do(route, "u", "w"); rr.Code != 200 {
					t.Errorf("%d %s", rr.Code, rr.Body)
				}
			})
		}
	}
}
