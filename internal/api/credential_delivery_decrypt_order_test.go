package api

// M-01: "every delivery calls creddelivery.Decide BEFORE it decrypts".
//
// internal/creddelivery/invariant_test.go proves that every function that
// opens a credential envelope also calls the gate; it cannot see the ORDER.
// These tests observe decryption itself (encryption.ObserveDecryptsForTesting)
// and prove, for every agent-side delivery path in that inventory, that a
// refused credential's envelopes are never handed to Decrypt, while an
// allowed credential's are (positive control, so a spy that sees nothing
// cannot pass the refusal cases).
//
// Refusal classes per path, where the path can refuse them at all:
//   - SEALED (always enforced),
//   - handle_only (always enforced, withheld),
//   - no_protected_path with delivery_v2 on.
// Paths whose consumer is Protected by design (MCP gateway, server-side
// refresh) are tested with the refusals they do have (plaintext endpoint,
// expired lease).

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// decryptSpy counts how often each envelope was handed to Decrypt.
type decryptSpy struct {
	mu   sync.Mutex
	seen map[string]int
}

func spyDecrypts(t *testing.T) *decryptSpy {
	t.Helper()
	s := &decryptSpy{seen: map[string]int{}}
	t.Cleanup(encryption.ObserveDecryptsForTesting(func(env string) {
		s.mu.Lock()
		s.seen[env]++
		s.mu.Unlock()
	}))
	return s
}

// of is the number of Decrypt calls on any of envs.
func (s *decryptSpy) of(envs ...string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range envs {
		if e != "" {
			n += s.seen[e]
		}
	}
	return n
}

// opened is the number of Decrypt calls on any envelope stored for the
// credential: its value, its OAuth client secret and refresh token, and every
// secret credential_fields part.
func (s *decryptSpy) opened(t *testing.T, db *sql.DB, credID string) int {
	t.Helper()
	return s.of(credEnvelopes(t, db, credID)...)
}

func credEnvelopes(t *testing.T, db *sql.DB, credID string) []string {
	t.Helper()
	var v, cs, rt string
	if err := db.QueryRowContext(context.Background(), `SELECT COALESCE(encrypted_value,''), COALESCE(oauth_client_secret_enc,''),
		COALESCE(oauth_refresh_token_enc,'') FROM credentials WHERE id = ?`, credID).Scan(&v, &cs, &rt); err != nil {
		t.Fatalf("read envelopes of %s: %v", credID, err)
	}
	out := []string{v, cs, rt}
	rows, err := db.QueryContext(context.Background(), `SELECT COALESCE(encrypted_value,'') FROM credential_fields WHERE credential_id = ?`, credID)
	if err != nil {
		t.Fatalf("read field envelopes of %s: %v", credID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	if !encryption.IsEncrypted(v) {
		t.Fatalf("credential %s has no real envelope; the spy could not see its decryption", credID)
	}
	return out
}

func assertNotOpened(t *testing.T, spy *decryptSpy, db *sql.DB, credIDs ...string) {
	t.Helper()
	for _, id := range credIDs {
		if n := spy.opened(t, db, id); n != 0 {
			t.Errorf("refused credential %s was decrypted %d time(s); Decide must come first", id, n)
		}
	}
}

func assertOpened(t *testing.T, spy *decryptSpy, db *sql.DB, credID string) {
	t.Helper()
	if spy.opened(t, db, credID) == 0 {
		t.Fatalf("positive control: allowed credential %s was never decrypted (the spy sees nothing?)", credID)
	}
}

// ---- A1 run boot set (/internal/agents/{id}/resolve) and the chat resolve ----

type resolveFn func(t *testing.T, h *InternalHandler, wsID, agentID string) *httptest.ResponseRecorder

var runResolvers = map[string]resolveFn{
	"agent": func(t *testing.T, h *InternalHandler, _, agentID string) *httptest.ResponseRecorder {
		return covCfg2Resolve(t, h, agentID)
	},
	"chat": func(t *testing.T, h *InternalHandler, wsID, agentID string) *httptest.ResponseRecorder {
		execOrFatal(t, h.db, `INSERT INTO chats (id, agent_id, workspace_id) VALUES ('chat-m01', ?, ?)`, agentID, wsID)
		req := httptest.NewRequest("GET", "/api/v1/internal/chats/chat-m01/resolve", nil)
		req.SetPathValue("chatId", "chat-m01")
		rr := httptest.NewRecorder()
		h.ResolveChat(rr, req)
		return rr
	},
}

func TestDecryptOrder_RunResolve(t *testing.T) {
	for name, resolve := range runResolvers {
		t.Run(name, func(t *testing.T) {
			t.Run("sealed refuses the run and opens nothing", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				seedRunCredential(t, h, wsID, agentID, "cr-sealed", "prod-db-password", "DB_PASSWORD", "GENERIC_SECRET", "NONE", "SEALED", false, credAgentDeliveryException)
				// An allowed sidecar key in the same run: a run-failing
				// refusal means nothing at all is decrypted.
				seedRunCredential(t, h, wsID, agentID, "cr-llm", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "", false, "")
				spy := spyDecrypts(t)
				rr := resolve(t, h, wsID, agentID)
				assertRunRefused(t, rr.Code, rr.Body.String(), "prod-db-password")
				assertNotOpened(t, spy, h.db, "cr-sealed", "cr-llm")
			})
			t.Run("handle_only is withheld unopened", func(t *testing.T) {
				for _, v2 := range []bool{false, true} {
					h, wsID, _, agentID := covCfg2Rig(t)
					h.SetCredentialDeliveryV2(v2)
					seedRunCredential(t, h, wsID, agentID, "cr-handle", "deploy-key", "DEPLOY_KEY", "GENERIC_SECRET", "NONE", "", true, credAgentDeliveryException)
					spy := spyDecrypts(t)
					rr := resolve(t, h, wsID, agentID)
					if rr.Code != http.StatusOK {
						t.Fatalf("v2=%v status = %d; body=%s", v2, rr.Code, rr.Body.String())
					}
					assertNotOpened(t, spy, h.db, "cr-handle")
				}
			})
			t.Run("no protected path with delivery_v2 refuses and opens nothing", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				h.SetCredentialDeliveryV2(true)
				seedRunCredential(t, h, wsID, agentID, "cr-plain", "gh-pat", "GH_TOKEN", "GENERIC_SECRET", "GITHUB", "", false, "")
				spy := spyDecrypts(t)
				rr := resolve(t, h, wsID, agentID)
				assertRunRefused(t, rr.Code, rr.Body.String(), "gh-pat")
				assertNotOpened(t, spy, h.db, "cr-plain")
			})
			t.Run("positive: admin exception is decrypted", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				h.SetCredentialDeliveryV2(true)
				seedRunCredential(t, h, wsID, agentID, "cr-exc", "gh-pat", "GH_TOKEN", "GENERIC_SECRET", "GITHUB", "", false, credAgentDeliveryException)
				spy := spyDecrypts(t)
				rr := resolve(t, h, wsID, agentID)
				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
				}
				assertOpened(t, spy, h.db, "cr-exc")
			})
		})
	}
}

// ---- A4 credentials bound to MCP servers (resolveAgentMCPServersGated) ----

func TestDecryptOrder_MCPBinding(t *testing.T) {
	t.Run("sealed", func(t *testing.T) {
		h, wsID, _, agentID := covCfg2Rig(t)
		seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-sealed", "sealed-mcp-token", "API_KEY", "SEALED", credAgentDeliveryException, gateCipher(t))
		spy := spyDecrypts(t)
		rr := covCfg2Resolve(t, h, agentID)
		assertRunRefused(t, rr.Code, rr.Body.String(), "sealed-mcp-token")
		assertNotOpened(t, spy, h.db, "cr-mcp-sealed")
	})
	t.Run("handle_only", func(t *testing.T) {
		h, wsID, _, agentID := covCfg2Rig(t)
		seedBoundMCPCredential(t, h, wsID, agentID, "stdio", "cr-mcp-handle", "handle-mcp-token", "API_KEY", "", credAgentDeliveryException, gateCipher(t))
		execOrFatal(t, h.db, `UPDATE credentials SET handle_only = 1 WHERE id = 'cr-mcp-handle'`)
		spy := spyDecrypts(t)
		rr := covCfg2Resolve(t, h, agentID)
		if strings.Contains(rr.Body.String(), gateRunPlaintext) {
			t.Fatalf("handle-only MCP credential value in the resolve body")
		}
		assertNotOpened(t, spy, h.db, "cr-mcp-handle")
	})
	t.Run("no protected path with delivery_v2", func(t *testing.T) {
		h, wsID, _, agentID := covCfg2Rig(t)
		h.SetCredentialDeliveryV2(true)
		seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-plain", "plain-mcp-token", "API_KEY", "", "", gateCipher(t))
		spy := spyDecrypts(t)
		rr := covCfg2Resolve(t, h, agentID)
		assertRunRefused(t, rr.Code, rr.Body.String(), "plain-mcp-token")
		assertNotOpened(t, spy, h.db, "cr-mcp-plain")
	})
	t.Run("positive: exception", func(t *testing.T) {
		h, wsID, _, agentID := covCfg2Rig(t)
		h.SetCredentialDeliveryV2(true)
		seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-exc", "exc-mcp-token", "API_KEY", "", credAgentDeliveryException, gateCipher(t))
		spy := spyDecrypts(t)
		rr := covCfg2Resolve(t, h, agentID)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
		}
		assertOpened(t, spy, h.db, "cr-mcp-exc")
	})
}

// ---- A3 OAuth access tokens (resolveOAuthAccessTokensGated) ----

func TestDecryptOrder_OAuthAccessToken(t *testing.T) {
	cases := []struct {
		name, sensitivity, agentDelivery string
		handleOnly, v2, wantOpen         bool
	}{
		{name: "sealed", sensitivity: "SEALED", agentDelivery: credAgentDeliveryException},
		{name: "handle_only", sensitivity: "STANDARD", agentDelivery: credAgentDeliveryException, handleOnly: true},
		{name: "no protected path with delivery_v2", sensitivity: "STANDARD", v2: true},
		{name: "positive: exception", sensitivity: "STANDARD", agentDelivery: credAgentDeliveryException, v2: true, wantOpen: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, wsID, _, agentID := covCfg2Rig(t)
			ho := 0
			if tc.handleOnly {
				ho = 1
			}
			execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity, handle_only, agent_delivery)
				VALUES ('cr-oa', ?, 'google-oa', ?, 'OAUTH2', 'NONE', 'ACTIVE', 'test-user-id', ?, ?, ?)`, wsID, gateCipher(t), tc.sensitivity, ho, tc.agentDelivery)
			g := h.newRunDeliveryGate(agentID)
			g.deliverV2 = tc.v2
			spy := spyDecrypts(t)
			out := h.resolveOAuthAccessTokensGated(httptest.NewRequest("GET", "/", nil), agentID,
				[]mcpCredEntry{{ID: "cr-oa", EnvVar: "GOOGLE_CLIENT_ID", Type: "OAUTH2", Value: "cid"}}, g)
			delivered := false
			for _, e := range out {
				if e.Value == gateRunPlaintext {
					delivered = true
				}
			}
			if tc.wantOpen {
				if !delivered {
					t.Fatalf("excepted OAuth token not delivered: %+v", out)
				}
				assertOpened(t, spy, h.db, "cr-oa")
				return
			}
			if delivered {
				t.Fatalf("refused OAuth token delivered: %+v", out)
			}
			assertNotOpened(t, spy, h.db, "cr-oa")
		})
	}
}

// ---- A5 default Composio key (buildDefaultComposioEntryGated) ----

func TestDecryptOrder_ComposioDefaultKey(t *testing.T) {
	cases := []struct {
		name, set string
		v2, want  bool
	}{
		{name: "sealed", set: `sensitivity = 'SEALED', agent_delivery = 'exception'`},
		{name: "handle_only", set: `handle_only = 1, agent_delivery = 'exception'`},
		{name: "no protected path with delivery_v2", v2: true},
		{name: "positive: exception", set: `agent_delivery = 'exception'`, v2: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setTestEncryptionKey(t)
			db := setupTestDB(t)
			h := covCfgHandler(db)
			h.SetComposioDefaultConnector(true, "https://base.example.com")
			h.SetCredentialDeliveryV2(tc.v2)
			userID := seedTestUser(t, db)
			wsID := seedTestWorkspace(t, db, userID)
			agentID := seedAgentRow(t, db, "agCmpM01", wsID, "", "Cmp", "cmpm01", "AGENT")
			dcSeedDefaults(t, db, wsID, "user-x", "mcp_x")
			covCfgEncCred(t, db, wsID, userID, "mkc", composioManagedKeyName, "API_KEY", "", "ak_live_m01")
			mustExec(t, db, `UPDATE composio_settings SET managed_credential_id='mkc' WHERE workspace_id=?`, wsID)
			if tc.set != "" {
				execOrFatal(t, db, `UPDATE credentials SET `+tc.set+` WHERE id = 'mkc'`)
			}
			g := h.newRunDeliveryGate(agentID)
			spy := spyDecrypts(t)
			e, ok := h.buildDefaultComposioEntryGated(httptest.NewRequest("GET", "/", nil), agentID, wsID, "mcp_x", "user-x", g)
			if tc.want {
				if !ok || e.CredToken != "ak_live_m01" {
					t.Fatalf("entry = %+v ok=%v, want the excepted key", e, ok)
				}
				assertOpened(t, spy, db, "mkc")
				return
			}
			if ok || e.CredToken != "" {
				t.Fatalf("refused managed key delivered: %+v", e)
			}
			assertNotOpened(t, spy, db, "mkc")
		})
	}
}

// ---- A2 ${VAR} references in MCP configs (resolveOneEnvVar) ----

func TestDecryptOrder_MCPVarReference(t *testing.T) {
	cases := []struct {
		name, set, ref, credType string
		oauth                    map[string]string
		v2, want                 bool
	}{
		{name: "sealed", set: `sensitivity = 'SEALED', agent_delivery = 'exception'`, ref: "SLACK_BOT_TOKEN", credType: "SECRET"},
		{name: "handle_only", set: `handle_only = 1, agent_delivery = 'exception'`, ref: "SLACK_BOT_TOKEN", credType: "SECRET"},
		{name: "no protected path with delivery_v2", ref: "SLACK_BOT_TOKEN", credType: "SECRET", v2: true},
		{name: "oauth client secret with delivery_v2", set: `agent_delivery = 'exception'`, ref: "SLACK_CLIENT_SECRET", credType: "OAUTH2",
			oauth: map[string]string{"oauth_client_id": "cid"}, v2: true},
		{name: "sealed oauth access token (no refresh either)", set: `sensitivity = 'SEALED', agent_delivery = 'exception'`, ref: "SLACK_BOT_TOKEN", credType: "OAUTH2",
			oauth: map[string]string{"oauth_client_id": "cid", "oauth_token_url": "https://oauth.example.com/token", "oauth_token_expires_at": "2000-01-01T00:00:00Z"}},
		{name: "positive: exception", set: `agent_delivery = 'exception'`, ref: "SLACK_BOT_TOKEN", credType: "SECRET", v2: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, wsID, agentID := mcpScopeRig(t)
			oauth := map[string]string{}
			for k, v := range tc.oauth {
				oauth[k] = v
			}
			if tc.credType == "OAUTH2" {
				oauth["oauth_client_secret_enc"] = covEnc(t, "client-secret-m01")
				oauth["oauth_refresh_token_enc"] = covEnc(t, "refresh-m01")
			}
			covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-var", "slack-bot-token-m01", tc.credType, covEnc(t, "xoxb-m01"), oauth)
			if tc.set != "" {
				execOrFatal(t, h.db, `UPDATE credentials SET `+tc.set+` WHERE id = 'cred-var'`)
			}
			execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('ac-var', ?, 'cred-var', 'SLACK_GRANTED', 1)`, agentID)
			g := h.newRunDeliveryGate(agentID)
			g.deliverV2 = tc.v2
			spy := spyDecrypts(t)
			out := h.autoResolveMCPCredentialsGated(context.Background(), agentID, wsID, nil, g, `{"mcpServers":{"s":{"env":{"T":"${`+tc.ref+`}"}}}}`)
			var got string
			for _, e := range out {
				if e.EnvVar == tc.ref {
					got = e.Value
				}
			}
			if tc.want {
				if got != "xoxb-m01" {
					t.Fatalf("excepted ${%s} = %q, want the value (out %+v)", tc.ref, got, out)
				}
				assertOpened(t, spy, h.db, "cred-var")
				return
			}
			if got == "xoxb-m01" || got == "client-secret-m01" || got == "refresh-m01" {
				t.Fatalf("refused ${%s} resolved to a secret", tc.ref)
			}
			assertNotOpened(t, spy, h.db, "cred-var")
		})
	}
}

// ---- MCP gateway upstream credential (mcpGatewayCredential) ----

// The gateway is a Protected consumer: SEALED and handle_only credentials go
// to it by design. Its refusals (plaintext endpoint, expired lease) are
// decided before decryption.
func TestDecryptOrder_MCPGateway(t *testing.T) {
	t.Run("plaintext endpoint", func(t *testing.T) {
		f := newMCPGwFixture(t)
		f.server(t, "srv-http", "streamable-http", "http://mcp.example.com", "bound-only")
		f.credential(t, "cred-http", mcpGwSecret, "SEALED")
		f.bind(t, f.agent, "srv-http", "cred-http", 1, "bearer", "")
		spy := spyDecrypts(t)
		_, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
		if len(resp.Refused) != 1 || resp.Refused[0].Reason != "plaintext_endpoint" {
			t.Fatalf("refused = %+v, want plaintext_endpoint", resp.Refused)
		}
		assertNotOpened(t, spy, f.db, "cred-http")
	})
	t.Run("expired lease", func(t *testing.T) {
		f := newMCPGwFixture(t)
		f.server(t, "srv-old", "streamable-http", "https://old.example.com", "bound-only")
		f.credential(t, "cred-old", mcpGwSecret, "STANDARD")
		f.bind(t, f.agent, "srv-old", "cred-old", 1, "bearer", "")
		mustExec(t, f.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority, expires_at)
			VALUES ('ac-old', ?, 'cred-old', 'OLD', 1, '2000-01-01T00:00:00Z')`, f.agent)
		spy := spyDecrypts(t)
		_, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
		if len(resp.Refused) != 1 || resp.Refused[0].Reason != "lease_expired" {
			t.Fatalf("refused = %+v, want lease_expired", resp.Refused)
		}
		assertNotOpened(t, spy, f.db, "cred-old")
	})
	t.Run("positive: sealed goes to the gateway", func(t *testing.T) {
		f := newMCPGwFixture(t)
		f.server(t, "srv-1", "streamable-http", "https://mcp.example.com", "bound-only")
		f.credential(t, "cred-sealed", mcpGwSecret, "SEALED")
		f.bind(t, f.agent, "srv-1", "cred-sealed", 1, "", "")
		spy := spyDecrypts(t)
		_, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
		if s := serverByID(resp.Servers, "srv-1"); s == nil || s.Credential == nil {
			t.Fatalf("sealed credential not served to the gateway: %+v", resp)
		}
		assertOpened(t, spy, f.db, "cred-sealed")
	})
}

// ---- crew service env (loadCrewDeliveredEnv) ----

func TestDecryptOrder_CrewServiceEnv(t *testing.T) {
	cases := []struct {
		name, set string
		v2, want  bool
	}{
		{name: "sealed", set: `sensitivity = 'SEALED', agent_delivery = 'exception'`},
		{name: "handle_only", set: `handle_only = 1, agent_delivery = 'exception'`},
		{name: "no protected path with delivery_v2", v2: true},
		{name: "positive: exception", set: `agent_delivery = 'exception'`, v2: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withProcessDeliveryV2(t, tc.v2)
			db, wsID, _ := seedHostBoundRig(t, "free", "", "")
			if tc.set != "" {
				execOrFatal(t, db, `UPDATE credentials SET `+tc.set+` WHERE id = 'hb-cred'`)
			}
			execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope, crew_id) VALUES ('hb-bind', ?, 'hb-cred', 'GH_TOKEN', 'CREW', 'hb-crew')`, wsID)
			spy := spyDecrypts(t)
			got, err := loadCrewDeliveredEnv(t.Context(), db, "hb-crew", map[string]bool{"GH_TOKEN": true})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want {
				if got["GH_TOKEN"] == "" {
					t.Fatalf("excepted GH_TOKEN withheld")
				}
				assertOpened(t, spy, db, "hb-cred")
				return
			}
			if _, ok := got["GH_TOKEN"]; ok {
				t.Fatalf("refused GH_TOKEN delivered to the crew service")
			}
			assertNotOpened(t, spy, db, "hb-cred")
		})
	}
}

// ---- Keeper /keeper/execute (vault fallback on a boot-store miss) ----

// Keeper is the handle-only use path (handle_only is allowed there) and has
// no no_protected_path refusal; SEALED is its refusal. The boot store is
// emptied so the value can only come from a vault decrypt.
func TestDecryptOrder_KeeperExecute(t *testing.T) {
	for _, tc := range []struct {
		sensitivity string
		want        bool
	}{{"SEALED", false}, {"STANDARD", true}} {
		t.Run(tc.sensitivity, func(t *testing.T) {
			h, ctr, body, credID := keeperGateRig(t, tc.sensitivity, "SECRET")
			h.WithSecrets(&mockSecretGetter{secrets: map[string]string{}})
			spy := spyDecrypts(t)
			w := doKeeperExecute(h, body)
			if tc.want {
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d; body=%s", w.Code, w.Body.String())
				}
				assertOpened(t, spy, h.db, credID)
				return
			}
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "prod-db-password") {
				t.Fatalf("status = %d body=%s, want 403 naming the credential", w.Code, w.Body.String())
			}
			if len(ctr.lastExecEnv) != 0 {
				t.Fatalf("command executed with env %v", ctr.lastExecEnv)
			}
			assertNotOpened(t, spy, h.db, credID)
		})
	}
}

// ---- delegation / peer-query hand-over (the agent and peer-query resolves) ----

func TestDecryptOrder_Handover(t *testing.T) {
	for name, load := range delegationLoaders {
		t.Run(name, func(t *testing.T) {
			t.Run("sealed", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				setHandoverDeliveryV2(t, h, false)
				seedRunCredential(t, h, wsID, agentID, "cr-d-sealed", "prod-db-password", "DB_PASSWORD", "GENERIC_SECRET", "NONE", "SEALED", false, credAgentDeliveryException)
				seedRunCredential(t, h, wsID, agentID, "cr-d-llm", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "", false, "")
				spy := spyDecrypts(t)
				if _, err := load(t, h, agentID); err == nil || !strings.Contains(err.Error(), "prod-db-password") {
					t.Fatalf("err = %v, want a refusal naming prod-db-password", err)
				}
				assertNotOpened(t, spy, h.db, "cr-d-sealed", "cr-d-llm")
			})
			t.Run("handle_only", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				setHandoverDeliveryV2(t, h, true)
				seedRunCredential(t, h, wsID, agentID, "cr-d-handle", "deploy-key", "DEPLOY_KEY", "GENERIC_SECRET", "NONE", "", true, credAgentDeliveryException)
				spy := spyDecrypts(t)
				if _, err := load(t, h, agentID); err != nil {
					t.Fatal(err)
				}
				assertNotOpened(t, spy, h.db, "cr-d-handle")
			})
			t.Run("no protected path with delivery_v2", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				setHandoverDeliveryV2(t, h, true)
				seedRunCredential(t, h, wsID, agentID, "cr-d-plain", "gh-pat", "GH_TOKEN", "GENERIC_SECRET", "GITHUB", "", false, "")
				spy := spyDecrypts(t)
				if _, err := load(t, h, agentID); err == nil || !strings.Contains(err.Error(), "gh-pat") {
					t.Fatalf("err = %v, want a refusal naming gh-pat", err)
				}
				assertNotOpened(t, spy, h.db, "cr-d-plain")
			})
			t.Run("positive: sidecar key", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				setHandoverDeliveryV2(t, h, true)
				seedRunCredential(t, h, wsID, agentID, "cr-d-llm", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "SEALED", false, "")
				spy := spyDecrypts(t)
				_, err := load(t, h, agentID)
				if name == "peer_query" {
					// No sidecar path: decided as agent_env, a SEALED key is
					// refused before it is opened (security review 4, #2).
					if err == nil || !strings.Contains(err.Error(), "anthropic") {
						t.Fatalf("err = %v, want a refusal naming anthropic", err)
					}
					assertNotOpened(t, spy, h.db, "cr-d-llm")
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				assertOpened(t, spy, h.db, "cr-d-llm")
			})
		})
	}
}

// ---- provider login re-render after a server-side refresh ----

// The login value is a system exception; the refresh token part is refused
// (SEALED login, or delivery_v2) and must not even be opened.
func TestDecryptOrder_ProviderLoginRerender(t *testing.T) {
	for _, tc := range []struct {
		name, sensitivity string
		v2                bool
	}{{"sealed flag off", "SEALED", false}, {"standard flag on", "STANDARD", true}} {
		t.Run(tc.name, func(t *testing.T) {
			d := rerenderFixture(t, tc.sensitivity, false)
			var refreshEnv string
			for _, f := range d.Fields {
				if f.Key == "refresh_token" {
					refreshEnv = f.EncryptedValue
				}
			}
			spy := spyDecrypts(t)
			g := newCredDeliveryGate(nil, newTestLogger(), tc.v2, "", "provider_login_rerender")
			if c := rerenderLoginCredential(context.Background(), g, []deliveredCredential{d}, "cr-login"); c == nil {
				t.Fatalf("login not re-rendered")
			}
			if n := spy.of(refreshEnv); n != 0 {
				t.Fatalf("refused refresh token decrypted %d time(s)", n)
			}
			if spy.of(d.EncryptedValue) == 0 {
				t.Fatalf("positive control: the login value was never decrypted")
			}
		})
	}
	t.Run("handle_only", func(t *testing.T) {
		d := rerenderFixture(t, "", true)
		envs := []string{d.EncryptedValue}
		for _, f := range d.Fields {
			envs = append(envs, f.EncryptedValue)
		}
		spy := spyDecrypts(t)
		g := newCredDeliveryGate(nil, newTestLogger(), false, "", "provider_login_rerender")
		if c := rerenderLoginCredential(context.Background(), g, []deliveredCredential{d}, "cr-login"); c != nil {
			t.Fatalf("handle-only login rendered")
		}
		if n := spy.of(envs...); n != 0 {
			t.Fatalf("handle-only login decrypted %d time(s)", n)
		}
	})
}

// ---- human reveal ----

func TestDecryptOrder_Reveal(t *testing.T) {
	r := newRevealRig(t)
	r.seedWorkspace(t, "ws-m01", true)
	r.seedMember(t, "ws-m01", "u-owner", "OWNER", []string{CapabilityChat, CapabilityCredentialReveal})
	r.seedCredential(t, "ws-m01", "u-owner", "cred-sealed", "PROD_DB_DSN", "postgres://sealed-m01", SensitivitySealed)
	r.seedCredential(t, "ws-m01", "u-owner", "cred-std", "GH_TOKEN", "ghp_m01", SensitivityStandard)
	spy := spyDecrypts(t)

	rec := r.doReveal(r.revealReq("cred-sealed", "ws-m01", "u-owner", "OWNER", validRevealReason))
	if rec.Code != http.StatusForbidden || bodyMentions(rec, "postgres://sealed-m01") {
		t.Fatalf("sealed reveal: status = %d body=%s, want 403 without the value", rec.Code, rec.Body.String())
	}
	assertNotOpened(t, spy, r.db, "cred-sealed")

	rec = r.doReveal(r.revealReq("cred-std", "ws-m01", "u-owner", "OWNER", validRevealReason))
	if rec.Code != http.StatusOK {
		t.Fatalf("standard reveal: status = %d body=%s", rec.Code, rec.Body.String())
	}
	assertOpened(t, spy, r.db, "cred-std")
}
