package api

// M-03 (PRD credentials 1.0): the subscription-login system exception is
// reserved for the Codex and Gemini login files; a SEALED value never reaches
// the agent except through them.
//
// Two halves of one rule are pinned here:
//
//   - A provider login in api_key mode is a metered key the orchestrator
//     delivers exactly like an API_KEY of its provider (credentialOAuthKind
//     returns oauthNone for it): through the sidecar CredStore where the run's
//     CLI does not read the key from its env, into the agent env otherwise.
//     The gate, the mode view and the orchestrator backstop classify it by
//     that real delivery, so a SEALED api_key login keeps working through the
//     sidecar and is refused where it would land in the agent env.
//   - A provider login's secret parts are decided for the agent's files (the
//     only consumer is the CLI login file). A SEALED Anthropic login's
//     id_token is refused, never decrypted and never in the resolve response;
//     a SEALED Codex login's id_token is the system exception and goes into
//     auth.json.
//
// The resolve responses of the two end-to-end scenarios are the fixture
// internal/orchestrator/testdata/m03_resolve_credentials.json, which the
// orchestrator's fake-runtime test (credentials_m03_login_e2e_test.go) runs
// and scans. Regenerate it with CREWSHIP_UPDATE_M03_FIXTURE=1 after an
// intended change and review the diff. Synthetic values only.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

const (
	m03AnthropicKey     = "M03CANARY-ANTHROPIC-KEY-4c1e9a7b20" //gitleaks:allow synthetic M-03 canary, not a key
	m03AnthropicIDToken = "M03CANARY-ANTHROPIC-IDTOKEN-8f3a6d1c55"
	m03CodexIDToken     = "M03CANARY-CODEX-IDTOKEN-2b7e0c9f14"
	m03CodexRefresh     = "M03CANARY-CODEX-REFRESH-6d5a3e8b91"
	m03FixturePath      = "../orchestrator/testdata/m03_resolve_credentials.json"
)

// m03CodexAccess is a synthetic Codex access token: a JWT whose claims carry
// the plan and account, expiring in 2100. The signature is not a signature.
func m03CodexAccess() string {
	claims := `{"exp":4102444800,"https://api.openai.com/auth":{"chatgpt_plan_type":"plus","chatgpt_account_id":"acct-m03"}}`
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".M03CANARY-CODEX-ACCESS-sig"
}

type m03Part struct {
	key, value string
	secret     bool
}

// seedM03Login seeds a provider login granted to the agent under envVar, with
// its parts (secret parts encrypted, the others cleartext).
func seedM03Login(t *testing.T, h *InternalHandler, wsID, agentID, id, name, envVar, provider, value, sensitivity string, parts []m03Part) {
	t.Helper()
	enc, err := encryption.Encrypt(value)
	if err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity, handle_only, agent_delivery)
		VALUES (?, ?, ?, ?, 'PROVIDER_LOGIN', ?, 'ACTIVE', 'test-user-id', ?, 0, '')`, id, wsID, name, enc, provider, sensitivity)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES (?, ?, ?, ?, 1)`,
		"ac-"+id, agentID, id, envVar)
	for i, p := range parts {
		if p.secret {
			pe, err := encryption.Encrypt(p.value)
			if err != nil {
				t.Fatal(err)
			}
			execOrFatal(t, h.db, `INSERT INTO credential_fields (credential_id, key, value, encrypted_value, is_secret, ordinal)
				VALUES (?, ?, NULL, ?, 1, ?)`, id, p.key, pe, i)
			continue
		}
		execOrFatal(t, h.db, `INSERT INTO credential_fields (credential_id, key, value, encrypted_value, is_secret, ordinal)
			VALUES (?, ?, ?, NULL, 0, ?)`, id, p.key, p.value, i)
	}
}

// fieldEnvelope is the stored envelope of one credential part.
func fieldEnvelope(t *testing.T, h *InternalHandler, credID, key string) string {
	t.Helper()
	var env string
	if err := h.db.QueryRow(`SELECT COALESCE(encrypted_value,'') FROM credential_fields WHERE credential_id = ? AND key = ?`, credID, key).Scan(&env); err != nil {
		t.Fatalf("read envelope of %s/%s: %v", credID, key, err)
	}
	if !encryption.IsEncrypted(env) {
		t.Fatalf("%s/%s has no real envelope; the spy could not see its decryption", credID, key)
	}
	return env
}

// m03ResolvedCredential is the part of a resolve response entry the
// orchestrator acts on: the fixture schema.
type m03ResolvedCredential struct {
	ID          string              `json:"id"`
	EnvVar      string              `json:"env_var"`
	Value       string              `json:"value"`
	Type        string              `json:"type"`
	Provider    string              `json:"provider,omitempty"`
	Sensitivity string              `json:"sensitivity,omitempty"`
	Fields      []mcpCredFieldEntry `json:"fields,omitempty"`
}

func m03Resolved(t *testing.T, body []byte) []m03ResolvedCredential {
	t.Helper()
	var resp struct {
		Credentials []m03ResolvedCredential `json:"credentials"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode resolve response: %v", err)
	}
	sort.Slice(resp.Credentials, func(i, j int) bool { return resp.Credentials[i].ID < resp.Credentials[j].ID })
	return resp.Credentials
}

// m03Scenarios are the two end-to-end runs, by fixture key.
var m03Scenarios = map[string]func(t *testing.T, h *InternalHandler, wsID, agentID string){
	// Claude Code with a SEALED Anthropic api_key login that carries a secret
	// part: the key goes to the sidecar, the part goes nowhere.
	"claude_code_sealed_anthropic_api_key_login": func(t *testing.T, h *InternalHandler, wsID, agentID string) {
		setAgentShape(t, h, agentID, "CLAUDE_CODE", "claude-sonnet-4-5")
		seedM03Login(t, h, wsID, agentID, "cr-m03-anthropic", "anthropic-metered", "ANTHROPIC_API_KEY", "ANTHROPIC", m03AnthropicKey, "SEALED",
			[]m03Part{{"id_token", m03AnthropicIDToken, true}, {"mode", "api_key", false}})
	},
	// Codex with a SEALED subscription login: the access token and id_token
	// are the system exception (auth.json), the refresh token never goes.
	"codex_sealed_subscription_login": func(t *testing.T, h *InternalHandler, wsID, agentID string) {
		setAgentShape(t, h, agentID, "CODEX_CLI", "gpt-5.5")
		seedM03Login(t, h, wsID, agentID, "cr-m03-codex", "chatgpt-seat", "OPENAI_API_KEY", "OPENAI", m03CodexAccess(), "SEALED",
			[]m03Part{{"refresh_token", m03CodexRefresh, true}, {"id_token", m03CodexIDToken, true},
				{"account_id", "acct-m03", false}, {"plan", "plus", false}, {"mode", "subscription", false}})
	},
}

// TestM03_LoginParts_ResolveEndToEnd is the API half of the end-to-end proof:
// with delivery_v2 on and off, through the run and the chat resolve, what
// Decide refuses is never decrypted and never in the response, what it allows
// is, and the response equals the fixture the orchestrator half runs.
func TestM03_LoginParts_ResolveEndToEnd(t *testing.T) {
	fixture := map[string][]m03ResolvedCredential{}
	for _, v2 := range []bool{false, true} {
		for name, seed := range m03Scenarios {
			for resolverName, resolve := range runResolvers {
				t.Run(name+"/"+resolverName+"/v2="+map[bool]string{false: "off", true: "on"}[v2], func(t *testing.T) {
					h, wsID, _, agentID := covCfg2Rig(t)
					h.SetCredentialDeliveryV2(v2)
					seed(t, h, wsID, agentID)
					spy := spyDecrypts(t)
					rr := resolve(t, h, wsID, agentID)
					if rr.Code != http.StatusOK {
						t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
					}
					body := rr.Body.String()
					switch name {
					case "claude_code_sealed_anthropic_api_key_login":
						idEnv := fieldEnvelope(t, h, "cr-m03-anthropic", "id_token")
						if n := spy.of(idEnv); n != 0 {
							t.Errorf("SEALED Anthropic login's id_token was decrypted %d time(s)", n)
						}
						assertOpened(t, spy, h.db, "cr-m03-anthropic") // the key itself: sidecar
						if strings.Contains(body, m03AnthropicIDToken) {
							t.Error("SEALED Anthropic login's id_token is in the resolve response")
						}
						assertM03Audit(t, h, "cr-m03-anthropic", []string{
							"withheld field agent_file " + creddelivery.ReasonSealedAgent,
						})
					case "codex_sealed_subscription_login":
						if n := spy.of(fieldEnvelope(t, h, "cr-m03-codex", "refresh_token")); n != 0 {
							t.Errorf("Codex refresh token was decrypted %d time(s)", n)
						}
						if n := spy.of(fieldEnvelope(t, h, "cr-m03-codex", "id_token")); n == 0 {
							t.Error("positive control: the Codex id_token (system exception) was never decrypted")
						}
						if strings.Contains(body, m03CodexRefresh) {
							t.Error("Codex refresh token is in the resolve response")
						}
						if !strings.Contains(body, m03CodexIDToken) {
							t.Error("Codex id_token is missing from the resolve response; auth.json cannot be rendered")
						}
						assertM03Audit(t, h, "cr-m03-codex", []string{
							"exception field agent_file " + creddelivery.ReasonProviderLogin,
							"exception value agent_file " + creddelivery.ReasonProviderLogin,
							"withheld refresh_token agent_file " + creddelivery.ReasonSealedAgent,
						})
					}
					got := m03Resolved(t, rr.Body.Bytes())
					if prev, ok := fixture[name]; ok && !reflect.DeepEqual(prev, got) {
						t.Errorf("response differs between resolvers or delivery_v2 settings:\n was: %+v\n now: %+v", prev, got)
					}
					fixture[name] = got
				})
			}
		}
	}
	if t.Failed() {
		return
	}
	if os.Getenv("CREWSHIP_UPDATE_M03_FIXTURE") == "1" {
		b, err := json.MarshalIndent(fixture, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.FromSlash(m03FixturePath), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(filepath.FromSlash(m03FixturePath))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var want map[string][]m03ResolvedCredential
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if !reflect.DeepEqual(want, fixture) {
		got, _ := json.MarshalIndent(fixture, "", "  ")
		t.Errorf("resolve responses differ from %s (the orchestrator half runs that file):\n%s", m03FixturePath, got)
	}
}

// assertM03Audit compares the credential's delivery audit rows, as
// "outcome part consumer reason", with want (order ignored).
func assertM03Audit(t *testing.T, h *InternalHandler, credID string, want []string) {
	t.Helper()
	var got []string
	for _, row := range deliveryAuditRows(t, h.db, credID) {
		got = append(got, strings.Join([]string{row["outcome"].(string), row["part"].(string), row["consumer"].(string), row["reason"].(string)}, " "))
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("audit of %s = %v, want %v", credID, got, want)
	}
}

// A SEALED Anthropic subscription login (a Claude setup-token) with a secret
// part fails the run before anything of it is decrypted, part included.
func TestM03_SealedAnthropicSubscriptionLoginOpensNothing(t *testing.T) {
	for _, v2 := range []bool{false, true} {
		h, wsID, _, agentID := covCfg2Rig(t)
		h.SetCredentialDeliveryV2(v2)
		seedM03Login(t, h, wsID, agentID, "cr-m03-claude", "claude-seat", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC", "sk-ant-oat01-M03CANARY", "SEALED",
			[]m03Part{{"id_token", m03AnthropicIDToken, true}, {"mode", "subscription", false}})
		spy := spyDecrypts(t)
		rr := covCfg2Resolve(t, h, agentID)
		assertRunRefused(t, rr.Code, rr.Body.String(), "claude-seat")
		assertNotOpened(t, spy, h.db, "cr-m03-claude")
		if strings.Contains(rr.Body.String(), m03AnthropicIDToken) {
			t.Error("refusal carries the id_token")
		}
	}
}

// An api_key-mode provider login is classified exactly like an API_KEY of the
// same provider under the same name, for every run shape: the gate follows
// the orchestrator's real delivery.
func TestM03_APIKeyLoginConsumerMirrorsAPIKey(t *testing.T) {
	keys := []deliveredCredential{
		{ID: "a", Provider: "ANTHROPIC", EnvVar: "ANTHROPIC_API_KEY"},
		{ID: "o", Provider: "OPENAI", EnvVar: "OPENAI_API_KEY"},
		{ID: "g", Provider: "GOOGLE", EnvVar: "GEMINI_API_KEY"},
		{ID: "r", Provider: "OPENROUTER", EnvVar: "OPENROUTER_API_KEY"},
		{ID: "c", Provider: "CURSOR", EnvVar: "CURSOR_API_KEY"},
		{ID: "f", Provider: "FACTORY", EnvVar: "FACTORY_API_KEY"},
		{ID: "s", Provider: "ANTHROPIC", EnvVar: "SEAT_LOGIN"},
	}
	runs := []agentRunShape{
		{},
		{CLIAdapter: "CLAUDE_CODE", LLMModel: "claude-sonnet-4-5"},
		{CLIAdapter: "CODEX_CLI", LLMModel: "gpt-5"},
		{CLIAdapter: "GEMINI_CLI", LLMModel: "gemini-2.5-pro"},
		{CLIAdapter: "CURSOR_CLI"},
		{CLIAdapter: "FACTORY_DROID"},
		{CLIAdapter: "OPENCODE", LLMModel: "anthropic/claude-sonnet-4-5"},
		{CLIAdapter: "OPENCODE", LLMModel: "openrouter/anthropic/claude-sonnet-4.5"},
	}
	sawEnv, sawProxy := false, false
	for _, k := range keys {
		for _, run := range runs {
			key := k
			key.Type = "API_KEY"
			login := k
			login.Type, login.LoginMode = "PROVIDER_LOGIN", "api_key"
			want := agentRunConsumer(key, run)
			if got := agentRunConsumer(login, run); got != want {
				t.Errorf("%s/%s on %+v: api_key login consumer = %s, API_KEY consumer = %s", k.Provider, k.EnvVar, run, got, want)
			}
			sawEnv = sawEnv || want == creddelivery.ConsumerAgentEnv
			sawProxy = sawProxy || want == creddelivery.ConsumerSidecarProxy
		}
	}
	if !sawEnv || !sawProxy {
		t.Fatal("the table must exercise both the sidecar and the agent env")
	}
	// Subscription logins keep their own consumers.
	for _, tc := range []struct {
		d    deliveredCredential
		want creddelivery.Consumer
	}{
		{deliveredCredential{Type: "PROVIDER_LOGIN", Provider: "OPENAI", EnvVar: "OPENAI_API_KEY", LoginMode: "subscription"}, creddelivery.ConsumerAgentFile},
		{deliveredCredential{Type: "PROVIDER_LOGIN", Provider: "OPENAI", EnvVar: "OPENAI_API_KEY"}, creddelivery.ConsumerAgentFile},
		{deliveredCredential{Type: "PROVIDER_LOGIN", Provider: "AWS_BEDROCK", EnvVar: "AWS_BEARER_TOKEN_BEDROCK", LoginMode: "api_key"}, creddelivery.ConsumerSidecarProxy},
	} {
		if got := agentRunConsumer(tc.d, agentRunShape{CLIAdapter: "OPENCODE", LLMModel: "anthropic/claude-sonnet-4-5"}); got != tc.want {
			t.Errorf("%s/%s/%q: consumer = %s, want %s", tc.d.Type, tc.d.Provider, tc.d.LoginMode, got, tc.want)
		}
	}
}

// Gate and mode view agree on an api_key login: protected for Claude Code,
// the agent env (SEALED refused) for an OpenCode run that is not routed.
func TestM03_APIKeyLogin_GateAndModeViewAgree(t *testing.T) {
	for _, tc := range []struct {
		adapter, model string
		consumer       creddelivery.Consumer
		mode           creddelivery.Mode
		reason         string
	}{
		{"CLAUDE_CODE", "claude-sonnet-4-5", creddelivery.ConsumerSidecarProxy, creddelivery.ModeProtected, creddelivery.ReasonSidecar},
		{"OPENCODE", "anthropic/claude-sonnet-4-5", creddelivery.ConsumerAgentEnv, creddelivery.ModeRefused, creddelivery.ReasonSealedAgent},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			h, wsID, _, agentID := covCfg2Rig(t)
			setAgentShape(t, h, agentID, tc.adapter, tc.model)
			seedLoginCredential(t, h, wsID, agentID, "cr-ak", "anthropic-metered", "ANTHROPIC_API_KEY",
				"PROVIDER_LOGIN", "ANTHROPIC", "api_key", "SEALED", "")
			spy := spyDecrypts(t)
			rr := covCfg2Resolve(t, h, agentID)
			if tc.mode == creddelivery.ModeRefused {
				assertRunRefused(t, rr.Code, rr.Body.String(), "anthropic-metered")
				assertNotOpened(t, spy, h.db, "cr-ak")
				rows := deliveryAuditRows(t, h.db, "cr-ak")
				if len(rows) != 1 || rows[0]["consumer"] != string(tc.consumer) || rows[0]["reason"] != tc.reason {
					t.Errorf("audit = %v, want one refused %s/%s row", rows, tc.consumer, tc.reason)
				}
			} else {
				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
				}
				assertOpened(t, spy, h.db, "cr-ak")
				if rows := deliveryAuditRows(t, h.db, "cr-ak"); len(rows) != 0 {
					t.Errorf("audit = %v, want none for a protected delivery", rows)
				}
			}
			rows, err := loadCredentialModeRows(t.Context(), h.db, []string{"cr-ak"}, "")
			if err != nil {
				t.Fatal(err)
			}
			m := computeCredentialDeliveryMode(rows["cr-ak"].facts, false)
			if m.Mode != tc.mode || m.Consumer != tc.consumer || m.Reason != tc.reason {
				t.Errorf("mode view = %s/%s via %s, want %s/%s via %s", m.Mode, m.Reason, m.Consumer, tc.mode, tc.reason, tc.consumer)
			}
		})
	}
}

// An MCP ${VAR} reference never resolves to an api_key login, as to any LLM
// key: neither by name (auto-resolve) nor to the delivered row itself, and the
// withhold is audited as the LLM-key reference refusal the orchestrator
// applies. A SEALED OpenAI one would otherwise be read as a Codex login file.
func TestM03_MCPReferenceToAPIKeyLogin(t *testing.T) {
	for _, ref := range []string{"OPENAI_KEY", "OPENAI_API_KEY"} {
		t.Run(ref, func(t *testing.T) {
			h, wsID, crewID, agentID := covCfg2Rig(t)
			setAgentShape(t, h, agentID, "CODEX_CLI", "gpt-5")
			seedLoginCredential(t, h, wsID, agentID, "cr-ak", "openai-key", "OPENAI_API_KEY",
				"PROVIDER_LOGIN", "OPENAI", "api_key", "SEALED", "")
			execOrFatal(t, h.db, `UPDATE crews SET mcp_config_json = ? WHERE id = ?`,
				`{"mcpServers":{"x":{"command":"npx","env":{"K":"${`+ref+`}"}}}}`, crewID)
			spy := spyDecrypts(t)
			rr := covCfg2Resolve(t, h, agentID)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
			}
			if ref != "OPENAI_API_KEY" {
				if v, ok := credValueFor(t, rr.Body.Bytes(), ref); ok || v != "" {
					t.Errorf("%s resolved for the MCP server", ref)
				}
			}
			if n := spy.opened(t, h.db, "cr-ak"); n != 1 {
				t.Errorf("login decrypted %d times, want once (the sidecar delivery only)", n)
			}
			if !hasLLMRefAudit(t, h, "cr-ak") {
				t.Errorf("no %s audit row", orchestrator.ReasonLLMKeyMCPReference)
			}
			for _, row := range deliveryAuditRows(t, h.db, "cr-ak") {
				if row["reason"] == creddelivery.ReasonProviderLogin {
					t.Errorf("api_key login audited as the login-file system exception: %v", row)
				}
			}
		})
	}
}
