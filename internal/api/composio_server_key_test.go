package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/encryption"
)

const composioTestServerKey = "ak_server_stand_in"

// composioServerKeyRig is one server with COMPOSIO_API_KEY set and two
// workspaces, "wa" and "wb", each with a member of every role. The stand-in for
// Composio keeps the key of every call it gets.
type composioServerKeyRig struct {
	h *ComposioHandler

	mu   sync.Mutex
	keys []string
}

func newComposioServerKeyRig(t *testing.T) *composioServerKeyRig {
	t.Helper()
	armTestEncryptionKey(t)
	db := setupTestDB(t)
	mustExec(t, db, `INSERT INTO users (id, email, full_name, instance_role) VALUES ('admin', 'admin@example.test', 'Admin', 'ADMIN')`)
	for _, ws := range []string{"wa", "wb"} {
		mustExec(t, db, `INSERT INTO users (id, email, full_name) VALUES (?1, ?1 || '@example.test', 'Owner')`, "own-"+ws)
		mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?1, ?1, ?1)`, ws)
		mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-' || ?1, ?1, 'own-' || ?1, 'OWNER')`, ws)
		seedComposioBindAgent(t, db, ws, "ag-"+ws)
	}
	c := &composioServerKeyRig{}
	fake := fakeComposioAPI(t,
		`{"items":[{"id":"ac_gm","name":"gmail-x","status":"ENABLED","toolkit":{"slug":"gmail"}},{"id":"ac_sl","name":"slack-x","status":"ENABLED","toolkit":{"slug":"slack"}}]}`,
		`{"items":[{"id":"ca_1","user_id":"someone-elsewhere","status":"ACTIVE","toolkit":{"slug":"gmail"}},{"id":"ca_2","user_id":"someone-elsewhere","status":"ACTIVE","toolkit":{"slug":"slack"}}]}`)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.keys = append(c.keys, r.Header.Get("x-api-key"))
		c.mu.Unlock()
		fake.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	c.h = NewComposioHandler(db, newComposioTestLogger(), &config.ComposioConfig{
		Enabled: true, APIKey: composioTestServerKey, BaseURL: front.URL, DefaultConnector: true,
	})
	return c
}

// used returns the keys Composio saw since the last call.
func (c *composioServerKeyRig) used() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := c.keys
	c.keys = nil
	return keys
}

// save stores a key the way a manager's save does, or with label NULL, the way
// older versions stored a copy for the default connector.
func (c *composioServerKeyRig) save(t *testing.T, ws, key string, label any) {
	t.Helper()
	enc, err := encryption.Encrypt(key)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, c.h.db, `INSERT INTO composio_settings (workspace_id, encrypted_api_key, label) VALUES (?, ?, ?)`, ws, enc, label)
}

func (c *composioServerKeyRig) routes(ws string) []composioRoute {
	acct, agent := map[string]string{"accountId": "ca_1"}, map[string]string{"agentId": "ag-" + ws}
	return []composioRoute{
		{"inventory", "GET", "", nil, c.h.ListInventory},
		{"toolkits", "GET", "", nil, c.h.ListToolkits},
		{"tools", "GET", "", nil, c.h.ListTools},
		{"trigger types", "GET", "", nil, c.h.ListTriggerTypes},
		{"active triggers", "GET", "", nil, c.h.ListActiveTriggers},
		{"create trigger", "POST", `{"slug":"GMAIL_NEW_GMAIL_MESSAGE","user_id":"someone-elsewhere"}`, nil, c.h.CreateTrigger},
		{"connect", "POST", `{"toolkit":"gmail","user_id":"someone-elsewhere"}`, nil, c.h.Connect},
		{"bind", "POST", `{"user_id":"someone-elsewhere","apps":[{"toolkit":"gmail"}]}`, agent, c.h.BindAgent},
		{"show default", "GET", "", nil, c.h.GetDefault},
		{"set default", "PUT", `{"user_id":"someone-elsewhere"}`, nil, c.h.SetDefault},
		{"revoke", "POST", "", acct, c.h.RevokeAccount},
		{"refresh", "POST", "", acct, c.h.RefreshAccount},
		{"delete", "DELETE", "", acct, c.h.DeleteAccount},
	}
}

func (c *composioServerKeyRig) do(rt composioRoute, user, ws string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(rt.method, "/?toolkit=gmail", strings.NewReader(rt.body))
	for k, v := range rt.path {
		req.SetPathValue(k, v)
	}
	rr := httptest.NewRecorder()
	rt.serve(rr, withWorkspaceUser(req, user, ws, "OWNER"))
	return rr
}

type composioRoute struct {
	name, method, body string
	path               map[string]string
	serve              http.HandlerFunc
}

// Without a key of its own a workspace has no Composio, whoever asks, and the
// answer names no account. That includes a copy an older version left there.
func TestComposioServerKey_IsNeverUsed(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *composioServerKeyRig){
		"no key saved": func(*testing.T, *composioServerKeyRig) {},
		"a copy of the server's key": func(t *testing.T, c *composioServerKeyRig) {
			c.save(t, "wa", composioTestServerKey, nil)
		},
		"a copy of an earlier server's key": func(t *testing.T, c *composioServerKeyRig) {
			c.save(t, "wa", "ak_server_before_it_changed", nil)
		},
		"the server's key saved by a person": func(t *testing.T, c *composioServerKeyRig) {
			c.save(t, "wa", composioTestServerKey, "Ours")
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newComposioServerKeyRig(t)
			prepare(t, c)
			c.save(t, "wb", "ak_wb", "")
			for _, rt := range c.routes("wa") {
				for _, who := range []string{"own-wa", "admin"} {
					rr := c.do(rt, who, "wa")
					if strings.Contains(rr.Body.String(), "someone-elsewhere") {
						t.Errorf("%s as %s shows an account: %s", rt.name, who, rr.Body)
					}
					if rt.method != "GET" && (rr.Code != http.StatusBadRequest || problemDetail(t, rr) != msgComposioNotConfigured) {
						t.Errorf("%s as %s: %d %s, want 400 that asks for the workspace's key", rt.name, who, rr.Code, rr.Body)
					}
				}
			}
			if keys := c.used(); len(keys) != 0 {
				t.Errorf("Composio was called with %q", keys)
			}
		})
	}
}

// Each workspace reaches Composio with its own key, on every route.
func TestComposioServerKey_EachWorkspaceUsesItsOwn(t *testing.T) {
	c := newComposioServerKeyRig(t)
	c.save(t, "wa", "ak_wa", "")
	c.save(t, "wb", "ak_wb", "Project B")
	for _, ws := range []string{"wa", "wb"} {
		for _, rt := range c.routes(ws) {
			if rr := c.do(rt, "own-"+ws, ws); rr.Code < 200 || rr.Code > 299 {
				t.Errorf("%s in %s: %d %s", rt.name, ws, rr.Code, rr.Body)
			}
			keys := c.used()
			if len(keys) == 0 {
				t.Errorf("%s in %s never reached Composio, so it proves nothing", rt.name, ws)
			}
			for _, key := range keys {
				if key != "ak_"+ws {
					t.Errorf("%s in %s used key %q", rt.name, ws, key)
				}
			}
		}
		var enc string
		if err := c.h.db.QueryRow(`SELECT encrypted_value FROM credentials WHERE workspace_id = ? AND name = ?`, ws, composioManagedKeyName).Scan(&enc); err != nil {
			t.Fatal(err)
		}
		if key, err := encryption.Decrypt(enc); err != nil || key != "ak_"+ws {
			t.Errorf("agents of %s get key %q (%v)", ws, key, err)
		}
	}
}

// A key that cannot be read stops every route before Composio is called.
func TestComposioServerKey_UnreadableKeyStops(t *testing.T) {
	for name, breakIt := range map[string]string{
		"cannot be decrypted": `INSERT INTO composio_settings (workspace_id, encrypted_api_key, label) VALUES ('wa', 'not-a-ciphertext', '')`,
		"cannot be read":      `ALTER TABLE composio_settings RENAME COLUMN encrypted_api_key TO gone`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newComposioServerKeyRig(t)
			mustExec(t, c.h.db, breakIt)
			for _, rt := range c.routes("wa") {
				if rr := c.do(rt, "own-wa", "wa"); rr.Code != http.StatusInternalServerError || problemDetail(t, rr) != msgComposioKeyUnreadable {
					t.Errorf("%s: %d %s, want 500 that says the key can't be read", rt.name, rr.Code, rr.Body)
				}
			}
			if keys := c.used(); len(keys) != 0 {
				t.Errorf("Composio was called with %q", keys)
			}
		})
	}
}

// Suspended apps stay listed, can be taken away without a key, and are not kept
// as they were when the agent's apps are saved again.
func TestComposioServerKey_SuspendedApps(t *testing.T) {
	suspended := func(t *testing.T) *composioServerKeyRig {
		c := newComposioServerKeyRig(t)
		c.save(t, "wa", "ak_wa", "")
		custom := composioRoute{"bind", "POST", `{"user_id":"someone-elsewhere","apps":[{"toolkit":"gmail","mode":"custom","tools":["GMAIL_FETCH_EMAILS"]}]}`,
			map[string]string{"agentId": "ag-wa"}, c.h.BindAgent}
		if rr := c.do(custom, "own-wa", "wa"); rr.Code != http.StatusOK {
			t.Fatalf("bind: %d %s", rr.Code, rr.Body)
		}
		mustExec(t, c.h.db, `UPDATE agent_mcp_bindings SET enabled = 0, credential_id = NULL`)
		c.used()
		return c
	}
	agent := map[string]string{"agentId": "ag-wa"}

	t.Run("listed as suspended", func(t *testing.T) {
		c := suspended(t)
		rr := c.do(composioRoute{"list", "GET", "", agent, c.h.ListAgentBindings}, "own-wa", "wa")
		if !strings.Contains(rr.Body.String(), `"suspended":true`) {
			t.Errorf("%s", rr.Body)
		}
		mustExec(t, c.h.db, `DELETE FROM composio_settings`)
		rr = c.do(composioRoute{"settings", "GET", "", nil, c.h.GetSettings}, "own-wa", "wa")
		if got := strings.TrimSpace(rr.Body.String()); got != `{"configured":false,"source":"none","reconnect":true,"reconnect_apps":[{"agent_id":"ag-wa","agent_name":"Binder","agent_slug":"ag-wa","toolkit":"gmail","mode":"custom"}]}` {
			t.Errorf("settings: %s", got)
		}
		req := httptest.NewRequest("GET", "/", nil)
		member := httptest.NewRecorder()
		c.h.GetSettings(member, withWorkspaceUser(req, "own-wa", "wa", "MEMBER"))
		if got := strings.TrimSpace(member.Body.String()); got != `{"configured":false,"source":"none","reconnect":true}` {
			t.Errorf("settings for a member: %s", got)
		}
	})
	t.Run("another app saved", func(t *testing.T) {
		c := suspended(t)
		rr := c.do(composioRoute{"other", "POST", `{"user_id":"someone-elsewhere","apps":[{"toolkit":"slack","mode":"full"}]}`, agent, c.h.BindAgent}, "own-wa", "wa")
		if rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		var off int
		if err := c.h.db.QueryRow(`SELECT COUNT(*) FROM agent_mcp_bindings WHERE agent_id = 'ag-wa' AND credential_id IS NULL AND enabled = 0`).Scan(&off); err != nil || off != 1 {
			t.Errorf("%d apps wait to be connected again, want 1 (%v)", off, err)
		}
	})
	t.Run("a key of unknown origin", func(t *testing.T) {
		c := newComposioServerKeyRig(t)
		c.save(t, "wa", "ak_old_copy", nil)
		state := composioRoute{"settings", "GET", "", nil, c.h.GetSettings}
		if got := strings.TrimSpace(c.do(state, "own-wa", "wa").Body.String()); got != `{"configured":false,"source":"none","reconnect":true,"suspended_key":true}` {
			t.Errorf("settings: %s", got)
		}
		if got := strings.TrimSpace(c.do(composioRoute{"remove", "DELETE", "", nil, c.h.DeleteSettings}, "own-wa", "wa").Body.String()); got != `{"configured":false,"source":"none"}` {
			t.Errorf("after removing it: %s", got)
		}
	})
	t.Run("not assignable", func(t *testing.T) {
		c := newComposioServerKeyRig(t)
		mustExec(t, c.h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, last_error, created_by)
			VALUES ('old', 'wa', 'composio-managed-key', 'sealed', 'API_KEY', 'CUSTOM', 'WORKSPACE', 'REVOKED', ?, 'own-wa')`, database.ComposioKeyOriginUnknown)
		ac := NewAgentHandler(c.h.db, newComposioTestLogger())
		add := composioRoute{"assign", "POST", `{"credential_id":"old","env_var_name":"KEY"}`, agent, ac.AddCredential}
		if rr := c.do(add, "own-wa", "wa"); rr.Code != http.StatusConflict {
			t.Errorf("assign to an agent: %d %s", rr.Code, rr.Body)
		}
		req := withWorkspaceUser(httptest.NewRequest("POST", "/", nil), "own-wa", "wa", "OWNER")
		if _, refusal, err := authorizeMCPBindingCredential(req, c.h.db, newComposioTestLogger(), false, "wa", "ag-wa", "srv", "workspace", "old", "create"); err != nil || refusal == nil || refusal.status != http.StatusConflict {
			t.Errorf("put on a server: %+v %v", refusal, err)
		}
	})
	t.Run("not carried over", func(t *testing.T) {
		c := suspended(t)
		rr := c.do(composioRoute{"keep", "POST", `{"user_id":"someone-elsewhere","apps":[{"toolkit":"gmail","mode":"custom"}]}`, agent, c.h.BindAgent}, "own-wa", "wa")
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%d %s, want 400 that asks for the tools", rr.Code, rr.Body)
		}
	})
	for _, rm := range []struct{ how, method, body string }{{"unbind", "DELETE", ""}, {"empty selection", "POST", `{"user_id":"someone-elsewhere","apps":[]}`}} {
		t.Run(rm.how, func(t *testing.T) {
			c := suspended(t)
			mustExec(t, c.h.db, `DELETE FROM composio_settings`)
			serve := c.h.UnbindAgent
			if rm.method == "POST" {
				serve = c.h.BindAgent
			}
			if rr := c.do(composioRoute{rm.how, rm.method, rm.body, agent, serve}, "own-wa", "wa"); rr.Code != http.StatusOK {
				t.Fatalf("%d %s", rr.Code, rr.Body)
			}
			var left int
			if err := c.h.db.QueryRow(`SELECT COUNT(*) FROM agent_mcp_bindings WHERE agent_id = 'ag-wa'`).Scan(&left); err != nil || left != 0 {
				t.Errorf("%d bindings left (%v)", left, err)
			}
			if keys := c.used(); len(keys) != 0 {
				t.Errorf("Composio was called with %q", keys)
			}
		})
	}
}

func TestComposioServerKey_CannotBeSaved(t *testing.T) {
	c := newComposioServerKeyRig(t)
	rr := c.do(composioRoute{"save", "PUT", `{"api_key":" ` + composioTestServerKey + ` "}`, nil, c.h.UpsertSettings}, "own-wa", "wa")
	if rr.Code != http.StatusBadRequest || problemDetail(t, rr) != msgComposioServerKey {
		t.Errorf("%d %s", rr.Code, rr.Body)
	}
	if keys := c.used(); len(keys) != 0 {
		t.Errorf("Composio was called with %q", keys)
	}
}

func TestDoctorNamesTheUnusedComposioKey(t *testing.T) {
	for _, tc := range []struct {
		set, copies bool
		err         error
		want        string
	}{
		{true, false, nil, "COMPOSIO_SERVER_KEY_UNUSED"},
		{false, true, nil, "COMPOSIO_OLD_KEYS"},
		{false, false, nil, "COMPOSIO_OLD_KEYS_UNKNOWN"},
		{false, false, errors.New("no table"), "COMPOSIO_OLD_KEYS_UNKNOWN"},
	} {
		h := &DoctorHandler{
			composioServerKey: func() bool { return tc.set },
			composioCopies:    func(context.Context) (bool, error) { return tc.copies, tc.err },
		}
		c := h.checkComposioKeys(t.Context())
		if c.Code != tc.want || !strings.Contains(strings.Join(c.Next, " "), "revoke every key this server ever had") {
			t.Errorf("%+v: %+v", tc, c)
		}
	}
}

func TestComposioSettingsChangedDuringWrite(t *testing.T) {
	for _, name := range []string{"bind", "set default", "save"} {
		for _, change := range []string{"remove", "replace"} {
			t.Run(name+"/"+change, func(t *testing.T) {
				c := newComposioServerKeyRig(t)
				c.save(t, "wa", "first", "")
				replacement, err := encryption.Encrypt("replacement")
				if err != nil {
					t.Fatal(err)
				}
				fake := fakeComposioAPI(t, `{"items":[{"id":"ac_gm","name":"gmail-x","status":"ENABLED","toolkit":{"slug":"gmail"}}]}`, `{"items":[]}`)
				var once sync.Once
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					once.Do(func() {
						var e error
						if change == "remove" {
							_, e = c.h.db.Exec("DELETE FROM composio_settings WHERE workspace_id='wa'")
						} else {
							_, e = c.h.db.Exec("UPDATE composio_settings SET encrypted_api_key=? WHERE workspace_id='wa'", replacement)
						}
						if e != nil {
							t.Error(e)
						}
					})
					fake.Config.Handler.ServeHTTP(w, r)
				}))
				defer front.Close()
				c.h.baseURL = front.URL
				route := composioRoute{"save", "PUT", `{"api_key":"other"}`, nil, c.h.UpsertSettings}
				for _, rt := range c.routes("wa") {
					if rt.name == name {
						route = rt
					}
				}
				if rr := c.do(route, "own-wa", "wa"); rr.Code != http.StatusConflict {
					t.Fatalf("status %d, want conflict", rr.Code)
				}
				var count int
				if err := c.h.db.QueryRow(`SELECT (SELECT count(*) FROM credentials)+(SELECT count(*) FROM workspace_mcp_servers)+(SELECT count(*) FROM agent_mcp_bindings)`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("unexpected writes: %d (%v)", count, err)
				}
				after, err := readComposioSettings(t.Context(), c.h.db, "wa")
				if err != nil || after.defaultServer.Valid || (change == "remove" && after.encrypted != "") || (change == "replace" && after.encrypted != replacement) {
					t.Fatal("the pending request overwrote settings")
				}
			})
		}
	}
}

func TestComposioManagedCredentialOwnership(t *testing.T) {
	for _, kind := range []string{"assigned secret", "unassigned secret", "managed copy", "managed copy with an extra grant"} {
		t.Run(kind, func(t *testing.T) {
			c := newComposioServerKeyRig(t)
			c.save(t, "wa", "workspace-key", "")
			db := c.h.db
			seedComposioBindAgent(t, db, "wa", "other")
			bind := composioRoute{"bind", "POST", `{"user_id":"person","apps":[{"toolkit":"gmail"}]}`, map[string]string{"agentId": "ag-wa"}, c.h.BindAgent}
			def := composioRoute{"default", "PUT", `{"user_id":"person"}`, nil, c.h.SetDefault}
			if strings.HasPrefix(kind, "managed") {
				if rr := c.do(bind, "own-wa", "wa"); rr.Code != 200 {
					t.Fatalf("initial bind: %d", rr.Code)
				}
			} else {
				covCfgEncCred(t, db, "wa", "own-wa", "ordinary", composioManagedKeyName, "API_KEY", "", "other-value")
				mustExec(t, db, "UPDATE credentials SET provider='CUSTOM' WHERE id='ordinary'")
			}
			var id, original string
			if err := db.QueryRow(`SELECT id,encrypted_value FROM credentials WHERE workspace_id='wa' AND name=?`, composioManagedKeyName).Scan(&id, &original); err != nil {
				t.Fatal(err)
			}
			assigned := kind == "assigned secret" || kind == "managed copy with an extra grant"
			if assigned {
				mustExec(t, db, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant','other',?,'OTHER')`, id)
			}
			c.used()
			routes := []composioRoute{bind, def}
			if kind != "managed copy" {
				routes = append(routes, composioRoute{"save", "PUT", `{"api_key":"replacement"}`, nil, c.h.UpsertSettings})
			}
			for _, route := range routes {
				rr := c.do(route, "own-wa", "wa")
				if kind == "managed copy" {
					if rr.Code != 200 {
						t.Fatalf("%s: %d", route.name, rr.Code)
					}
					var linked string
					if err := db.QueryRow("SELECT managed_credential_id FROM composio_settings WHERE workspace_id='wa'").Scan(&linked); err != nil || linked != id {
						t.Fatal("managed link lost")
					}
					continue
				}
				if rr.Code != 409 || !strings.Contains(rr.Body.String(), "composio-managed-key") || len(c.used()) != 0 {
					t.Fatalf("%s: expected local conflict, status %d", route.name, rr.Code)
				}
				var unchanged bool
				if err := db.QueryRow(`SELECT encrypted_value=? AND name=? AND status='ACTIVE'
      AND (SELECT count(*) FROM agent_credentials WHERE credential_id=credentials.id)=?
      AND NOT EXISTS(SELECT 1 FROM composio_settings WHERE workspace_id='wa' AND default_mcp_server_id IS NOT NULL)
      FROM credentials WHERE id=?`, original, composioManagedKeyName, assigned, id).Scan(&unchanged); err != nil || !unchanged {
					t.Fatalf("credential or grants changed: %v", err)
				}
			}
		})
	}
}
