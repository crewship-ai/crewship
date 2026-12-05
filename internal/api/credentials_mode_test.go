package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/creddelivery"
)

func credentialsConfigWithGateway() *config.CredentialsConfig {
	return &config.CredentialsConfig{MCPGatewayV1: true}
}

// The delivery mode an admin sees (PRD §1, §3, M-02) is creddelivery.Decide's
// answer for the consumer the credential would actually be handed to. These
// tests pin, per catalog row, which consumer that is and what the admin sees.

func TestCredentialDeliveryMode_Catalog(t *testing.T) {
	const (
		P = creddelivery.ModeProtected
		E = creddelivery.ModeException
		R = creddelivery.ModeRefused
	)
	cases := []struct {
		name         string
		facts        credentialModeFacts
		gateway      bool
		wantMode     creddelivery.Mode
		wantReason   string
		wantConsumer creddelivery.Consumer
	}{
		// LLM keys routed by the sidecar proxy.
		{"anthropic api key", credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"openai api key", credentialModeFacts{Type: "API_KEY", Provider: "OPENAI"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"gemini api key", credentialModeFacts{Type: "API_KEY", Provider: "GOOGLE"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"openrouter api key", credentialModeFacts{Type: "API_KEY", Provider: "OPENROUTER"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"openai-compat endpoint", credentialModeFacts{Type: "API_KEY", Provider: "OPENAI_COMPAT"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"provider column lower case", credentialModeFacts{Type: "API_KEY", Provider: "anthropic"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"routed by env var name", credentialModeFacts{Type: "API_KEY", Provider: "", EnvVars: []string{"OPENAI_API_KEY"}, DirectDelivery: true}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		// A SECRET is written to /secrets whatever its name (security review 2, finding 3).
		{"secret named like an llm key", credentialModeFacts{Type: "SECRET", Provider: "", EnvVars: []string{"OPENAI_API_KEY"}, DirectDelivery: true}, false, R, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentEnv},
		{"sealed api key stays protected", credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC", Sensitivity: "SEALED"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"provider login in api_key mode", credentialModeFacts{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "api_key"}, false, P, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},

		// Provider logins (subscription seats): agent env or auth file.
		{"sealed chatgpt login is a system exception via auth file", credentialModeFacts{Type: "PROVIDER_LOGIN", Provider: "OPENAI", Sensitivity: "SEALED"}, false, E, creddelivery.ReasonProviderLogin, creddelivery.ConsumerAgentFile},
		{"sealed gemini login is a system exception via auth file", credentialModeFacts{Type: "PROVIDER_LOGIN", Provider: "GOOGLE", LoginMode: "subscription", Sensitivity: "SEALED"}, false, E, creddelivery.ReasonProviderLogin, creddelivery.ConsumerAgentFile},
		// Codex and Gemini logins (AI_CLI_TOKEN, PROVIDER_LOGIN) are a system
		// exception whatever their sensitivity (catalog §3); no approval needed.
		{"codex login file", credentialModeFacts{Type: "AI_CLI_TOKEN", Provider: "OPENAI", AgentDelivery: "exception"}, false, E, creddelivery.ReasonProviderLogin, creddelivery.ConsumerAgentFile},
		{"gemini login file", credentialModeFacts{Type: "AI_CLI_TOKEN", Provider: "GOOGLE"}, false, E, creddelivery.ReasonProviderLogin, creddelivery.ConsumerAgentFile},
		// The Claude setup-token is a long-lived token (owner decision D6):
		// never when SEALED, otherwise only under an admin exception.
		{"sealed claude subscription login is refused", credentialModeFacts{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "subscription", Sensitivity: "SEALED"}, false, R, creddelivery.ReasonSealedLongLivedToken, creddelivery.ConsumerAgentEnv},
		{"sealed claude setup-token ignores a stored exception", credentialModeFacts{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Sensitivity: "SEALED", AgentDelivery: "exception"}, false, R, creddelivery.ReasonSealedLongLivedToken, creddelivery.ConsumerAgentEnv},
		{"claude setup-token without exception is refused", credentialModeFacts{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC"}, false, R, creddelivery.ReasonLongLivedTokenNoException, creddelivery.ConsumerAgentEnv},
		{"claude subscription login without exception is refused", credentialModeFacts{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC"}, false, R, creddelivery.ReasonLongLivedTokenNoException, creddelivery.ConsumerAgentEnv},
		{"claude setup-token with exception", credentialModeFacts{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", AgentDelivery: "exception"}, false, E, creddelivery.ReasonLongLivedTokenException, creddelivery.ConsumerAgentEnv},
		{"claude subscription login with exception", credentialModeFacts{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "subscription", AgentDelivery: "exception"}, false, E, creddelivery.ReasonLongLivedTokenException, creddelivery.ConsumerAgentEnv},

		// Cursor, Factory: no proxy, agent env.
		{"cursor without approval", credentialModeFacts{Type: "API_KEY", Provider: "CURSOR"}, false, R, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentEnv},
		{"cursor with approval", credentialModeFacts{Type: "API_KEY", Provider: "CURSOR", AgentDelivery: "exception"}, false, E, creddelivery.ReasonAdminException, creddelivery.ConsumerAgentEnv},
		{"factory by env var stays agent env", credentialModeFacts{Type: "API_KEY", Provider: "FACTORY", EnvVars: []string{"FACTORY_API_KEY"}, DirectDelivery: true}, false, R, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentEnv},

		// HTTP MCP: gateway when the flag is on, agent MCP config otherwise.
		{"http mcp via gateway", credentialModeFacts{Type: "API_KEY", Provider: "NONE", MCPTransports: []string{"streamable-http"}}, true, P, creddelivery.ReasonSidecar, creddelivery.ConsumerMCPGateway},
		// The gateway does not serve SSE (security review 2, finding 10).
		{"sse mcp via gateway", credentialModeFacts{Type: "SECRET", MCPTransports: []string{"sse"}}, true, R, reasonMCPGatewaySSE, creddelivery.ConsumerMCPGateway},
		{"http mcp without gateway", credentialModeFacts{Type: "API_KEY", Provider: "NONE", MCPTransports: []string{"streamable-http"}}, false, R, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentFile},
		{"http mcp without gateway, approved", credentialModeFacts{Type: "API_KEY", Provider: "NONE", MCPTransports: []string{"streamable-http"}, AgentDelivery: "exception"}, false, E, creddelivery.ReasonAdminException, creddelivery.ConsumerAgentFile},
		{"sealed http mcp via gateway", credentialModeFacts{Type: "SECRET", Sensitivity: "SEALED", MCPTransports: []string{"streamable-http"}}, true, P, creddelivery.ReasonSidecar, creddelivery.ConsumerMCPGateway},

		// stdio MCP (incl. GitHub MCP): env of a process with the agent UID.
		{"stdio mcp without approval", credentialModeFacts{Type: "SECRET", Provider: "GITHUB", MCPTransports: []string{"stdio"}}, true, R, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerStdioMCP},
		{"stdio mcp with approval", credentialModeFacts{Type: "SECRET", Provider: "GITHUB", MCPTransports: []string{"stdio"}, AgentDelivery: "exception"}, true, E, creddelivery.ReasonAdminException, creddelivery.ConsumerStdioMCP},

		// Generic secrets, SSH, certificates.
		{"generic secret", credentialModeFacts{Type: "SECRET", Provider: "GITHUB"}, false, R, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentEnv},
		{"generic secret approved", credentialModeFacts{Type: "GENERIC_SECRET", AgentDelivery: "exception"}, false, E, creddelivery.ReasonAdminException, creddelivery.ConsumerAgentEnv},
		{"ssh key is a file", credentialModeFacts{Type: "SSH_KEY"}, false, R, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentFile},

		// SEALED and handle_only are never an exception (M-03).
		{"sealed secret ignores a stored exception", credentialModeFacts{Type: "SECRET", Sensitivity: "SEALED", AgentDelivery: "exception"}, false, R, creddelivery.ReasonSealedAgent, creddelivery.ConsumerAgentEnv},
		{"handle-only ignores a stored exception", credentialModeFacts{Type: "SECRET", HandleOnly: true, AgentDelivery: "exception"}, false, R, creddelivery.ReasonHandleOnly, creddelivery.ConsumerAgentEnv},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// delivery_v2 on: these cases are about the run paths; the
			// peer-query exposure with the flag off is
			// TestModeViewPeerQueryExposure.
			f := tc.facts
			f.DeliveryV2 = true
			got := computeCredentialDeliveryMode(f, tc.gateway)
			if got.Mode != tc.wantMode || got.Reason != tc.wantReason || got.Consumer != tc.wantConsumer {
				t.Fatalf("got %s/%s via %s, want %s/%s via %s (consumers %v)",
					got.Mode, got.Reason, got.Consumer, tc.wantMode, tc.wantReason, tc.wantConsumer, got.Consumers)
			}
			if got.Mode == creddelivery.ModeException && tc.facts.Sensitivity == "SEALED" && tc.facts.Type != "PROVIDER_LOGIN" {
				t.Fatalf("M-03: a SEALED credential was computed as EXCEPTION")
			}
		})
	}
}

// The worst consumer decides: one plaintext path is enough for the agent to
// hold the value, so a credential protected on one path and refused on
// another is shown as refused, naming the refused path.
func TestCredentialDeliveryMode_WorstConsumerWins(t *testing.T) {
	f := credentialModeFacts{Type: "SECRET", MCPTransports: []string{"streamable-http", "stdio"}}
	got := computeCredentialDeliveryMode(f, true)
	if got.Mode != creddelivery.ModeRefused || got.Consumer != creddelivery.ConsumerStdioMCP {
		t.Fatalf("got %s via %s, want REFUSED via stdio_mcp", got.Mode, got.Consumer)
	}
	if len(got.Consumers) != 2 {
		t.Fatalf("consumers = %v, want gateway + stdio", got.Consumers)
	}

	// An LLM key that is ALSO bound to a stdio MCP server is not protected.
	f = credentialModeFacts{Type: "API_KEY", Provider: "OPENAI", MCPTransports: []string{"stdio"}, DirectDelivery: true}
	got = computeCredentialDeliveryMode(f, true)
	if got.Mode != creddelivery.ModeRefused || got.Consumer != creddelivery.ConsumerStdioMCP {
		t.Fatalf("got %s via %s, want REFUSED via stdio_mcp", got.Mode, got.Consumer)
	}
}

// A credential bound only to an HTTP MCP server is judged by that server: it
// is not also counted as an agent-env delivery it never has.
func TestCredentialDeliveryMode_MCPOnlyCredentialIgnoresPrimaryPath(t *testing.T) {
	f := credentialModeFacts{Type: "SECRET", MCPTransports: []string{"streamable-http"}}
	got := computeCredentialDeliveryMode(f, true)
	if got.Mode != creddelivery.ModeProtected || len(got.Consumers) != 1 {
		t.Fatalf("got %s %v, want PROTECTED via the gateway only", got.Mode, got.Consumers)
	}
	f.DirectDelivery = true
	got = computeCredentialDeliveryMode(f, true)
	if got.Mode != creddelivery.ModeRefused || got.Consumer != creddelivery.ConsumerAgentEnv {
		t.Fatalf("with a direct grant too: got %s via %s, want REFUSED via agent_env", got.Mode, got.Consumer)
	}
}

// --- HTTP: list, get and the crew view carry the mode ---

type modeRig struct {
	r        *Router
	ownerTok string
	member   string
	wsID     string
}

func seedModeRig(t *testing.T, opts ...RouterOption) modeRig {
	t.Helper()
	// delivery_v2 on: the mode-view rig tests the run paths; the peer-query
	// exposure with the flag off is TestModeViewPeerQueryExposure.
	withProcessDeliveryV2(t, true)
	db := setupTestDB(t)
	ensureEncryptionKey(t)
	ownerID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, ownerID)
	seedCrew(t, db, "mode-crew", wsID, "Mode", "mode")
	seedCrew(t, db, "other-crew", wsID, "Other", "other")
	seedAgent(t, db, "mode-agent", wsID, "mode-crew", "A", "mode-a")
	seedAgent(t, db, "other-agent", wsID, "other-crew", "B", "other-b")
	ins := func(id, name, typ, provider, sens string, handleOnly int) {
		execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, sensitivity, handle_only, created_by, created_at, updated_at)
			VALUES (?, ?, ?, 'enc', ?, ?, 'WORKSPACE', 'ACTIVE', ?, ?, ?, datetime('now'), datetime('now'))`,
			id, wsID, name, typ, provider, sens, handleOnly, ownerID)
	}
	ins("c-llm", "ANTHROPIC_KEY", "API_KEY", "ANTHROPIC", "STANDARD", 0)
	ins("c-gh", "GH_TOKEN", "SECRET", "GITHUB", "STANDARD", 0)
	ins("c-sealed", "SEALED_SECRET", "SECRET", "NONE", "SEALED", 0)
	ins("c-mcp", "MCP_BEARER", "API_KEY", "NONE", "STANDARD", 0)
	ins("c-other", "OTHER_SECRET", "SECRET", "NONE", "STANDARD", 0)
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority, created_at) VALUES
		('ac1','mode-agent','c-llm','ANTHROPIC_API_KEY',0,datetime('now')),
		('ac2','mode-agent','c-gh','GH_TOKEN',0,datetime('now')),
		('ac3','other-agent','c-other','OTHER',0,datetime('now'))`)
	execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES ('c-sealed','mode-crew')`)
	execOrFatal(t, db, `UPDATE credentials SET scope='CREW', crew_id='mode-crew' WHERE id='c-sealed'`)
	execOrFatal(t, db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, enabled, default_access, created_at, updated_at)
		VALUES ('mode-srv', ?, 'remote', 'Remote', 'streamable-http', 'https://mcp.example.com', 1, 'all', datetime('now'), datetime('now'))`, wsID)
	execOrFatal(t, db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, enabled, created_at)
		VALUES ('mode-bind','mode-agent','mode-srv','workspace','c-mcp',1,datetime('now'))`)
	execOrFatal(t, db, `UPDATE credentials SET agent_delivery='exception', agent_delivery_reason='legacy CLI needs it', agent_delivery_by=?, agent_delivery_at='2026-12-05T10:00:00Z' WHERE id='c-gh'`, ownerID)

	ownerTok := mintTokenFor(t, db, ownerID, "modeowner0000000000000000")
	memberTok := seedRoleMemberToken(t, db, wsID, "mode-member", "MEMBER", "modemember000000000000000")
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	return modeRig{r: r, ownerTok: ownerTok, member: memberTok, wsID: wsID}
}

// queryReq is hostsReq for a path that already carries a query string.
func queryReq(t *testing.T, r *Router, tok, path string) hostsHTTP {
	t.Helper()
	if !strings.Contains(path, "?") {
		return hostsReq(t, r, "GET", tok, path, "")
	}
	req := httptest.NewRequest("GET", path+"&workspace_id=test-workspace-id", nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return hostsHTTP{rr.Code, rr.Body.String()}
}

func modeGet(t *testing.T, rig modeRig, tok, path string, out any) int {
	t.Helper()
	res := queryReq(t, rig.r, tok, path)
	if res.code == http.StatusOK && out != nil {
		if err := json.Unmarshal([]byte(res.body), out); err != nil {
			t.Fatalf("decode %s: %v (%s)", path, err, res.body)
		}
	}
	return res.code
}

// M-02 (API): GET /credentials and GET /credentials/{id} carry the mode, the
// reason, the consumers and the approved exception.
func TestCredentialDeliveryMode_ExposedOnListAndGet(t *testing.T) {
	rig := seedModeRig(t)
	var list []credentialResponse
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/credentials", &list); code != 200 {
		t.Fatalf("list: %d", code)
	}
	want := map[string]struct{ mode, reason string }{
		"c-llm":    {"PROTECTED", creddelivery.ReasonSidecar},
		"c-gh":     {"EXCEPTION", creddelivery.ReasonAdminException},
		"c-sealed": {"REFUSED", creddelivery.ReasonSealedAgent},
		"c-mcp":    {"REFUSED", creddelivery.ReasonNoProtectedPath}, // gateway flag off
		"c-other":  {"REFUSED", creddelivery.ReasonNoProtectedPath},
	}
	seen := 0
	for _, c := range list {
		w, ok := want[c.ID]
		if !ok {
			continue
		}
		seen++
		if c.DeliveryMode != w.mode || c.DeliveryReason != w.reason {
			t.Errorf("%s: %s/%s, want %s/%s", c.ID, c.DeliveryMode, c.DeliveryReason, w.mode, w.reason)
		}
		if len(c.DeliveryConsumers) == 0 {
			t.Errorf("%s: no consumers listed", c.ID)
		}
		if (c.ID == "c-gh") != (c.AgentDeliveryException != nil) {
			t.Errorf("%s: exception = %+v", c.ID, c.AgentDeliveryException)
		}
	}
	if seen != len(want) {
		t.Fatalf("saw %d of %d credentials", seen, len(want))
	}

	var one credentialResponse
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/credentials/c-gh", &one); code != 200 {
		t.Fatalf("get: %d", code)
	}
	if one.DeliveryMode != "EXCEPTION" || one.AgentDeliveryException == nil ||
		one.AgentDeliveryException.Reason != "legacy CLI needs it" || one.AgentDeliveryException.ApprovedBy == "" {
		t.Fatalf("get c-gh = %s %+v", one.DeliveryMode, one.AgentDeliveryException)
	}

	// The paginated envelope carries it too.
	var page credentialListPage
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/credentials?paginate=true", &page); code != 200 || len(page.Credentials) == 0 {
		t.Fatalf("paginated: %d", code)
	}
	for _, c := range page.Credentials {
		if c.DeliveryMode == "" {
			t.Fatalf("paginated %s has no mode", c.ID)
		}
	}
}

// The rollout flag changes what an HTTP MCP credential is: with the gateway
// on, it never reaches the agent and is protected.
func TestCredentialDeliveryMode_GatewayFlagProtectsHTTPMCP(t *testing.T) {
	rig := seedModeRig(t, WithCredentialsConfig(credentialsConfigWithGateway()))
	var one credentialResponse
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/credentials/c-mcp", &one); code != 200 {
		t.Fatalf("get: %d", code)
	}
	if one.DeliveryMode != "PROTECTED" || one.DeliveryReason != creddelivery.ReasonSidecar ||
		len(one.DeliveryConsumers) != 1 || one.DeliveryConsumers[0] != string(creddelivery.ConsumerMCPGateway) {
		t.Fatalf("c-mcp with gateway = %s/%s %v", one.DeliveryMode, one.DeliveryReason, one.DeliveryConsumers)
	}
}

// M-02 (crew): the crew view lists exactly what the crew's agents receive,
// refused items first, with a summary an admin reads before a run.
func TestCrewCredentialModes_Endpoint(t *testing.T) {
	rig := seedModeRig(t)
	var out crewCredentialModesResponse
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/crews/mode-crew/credential-modes", &out); code != 200 {
		t.Fatalf("crew view: %d", code)
	}
	got := map[string]string{}
	for _, it := range out.Credentials {
		got[it.CredentialID] = it.DeliveryMode
	}
	want := map[string]string{"c-llm": "PROTECTED", "c-gh": "EXCEPTION", "c-sealed": "REFUSED", "c-mcp": "REFUSED"}
	if len(got) != len(want) {
		t.Fatalf("crew credentials = %v, want %v", got, want)
	}
	for id, m := range want {
		if got[id] != m {
			t.Errorf("%s = %q, want %q", id, got[id], m)
		}
	}
	if _, leaked := got["c-other"]; leaked {
		t.Fatalf("another crew's credential is listed")
	}
	if out.Summary["PROTECTED"] != 1 || out.Summary["EXCEPTION"] != 1 || out.Summary["REFUSED"] != 2 {
		t.Fatalf("summary = %v", out.Summary)
	}
	if out.Credentials[0].DeliveryMode != "REFUSED" || out.Credentials[1].DeliveryMode != "REFUSED" {
		t.Fatalf("refused items must sort first: %+v", out.Credentials)
	}
	for _, it := range out.Credentials {
		if it.CredentialID == "c-gh" && (it.AgentDeliveryException == nil || it.AgentDeliveryException.Reason == "") {
			t.Fatalf("exception reason missing in crew view: %+v", it)
		}
	}

	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/crews/no-such-crew/credential-modes", nil); code != http.StatusNotFound {
		t.Fatalf("unknown crew: %d, want 404", code)
	}
	if code := modeGet(t, rig, "", "/api/v1/crews/mode-crew/credential-modes", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d, want 401", code)
	}
}

// A MEMBER sees the crew view only for credentials GET /credentials would show
// them: crew-linked items of a crew they are not in stay hidden.
func TestCrewCredentialModes_MemberVisibility(t *testing.T) {
	rig := seedModeRig(t)
	var out crewCredentialModesResponse
	if code := modeGet(t, rig, rig.member, "/api/v1/crews/mode-crew/credential-modes", &out); code != 200 {
		t.Fatalf("member crew view: %d", code)
	}
	for _, it := range out.Credentials {
		if it.CredentialID == "c-sealed" {
			t.Fatalf("crew-linked credential of a crew the member is not in was listed: %+v", it)
		}
	}
}

// The crew view and the per-credential read never carry a value.
func TestCredentialDeliveryMode_NoValueInResponses(t *testing.T) {
	rig := seedModeRig(t)
	for _, p := range []string{"/api/v1/credentials", "/api/v1/crews/mode-crew/credential-modes"} {
		res := hostsReq(t, rig.r, "GET", rig.ownerTok, p, "")
		if strings.Contains(res.body, `"encrypted_value"`) {
			t.Fatalf("%s leaks encrypted_value", p)
		}
	}
}

// The create response carries the delivery mode like GET does. Found on dev3:
// a freshly created credential came back with an empty delivery_mode.
func TestCredentialDeliveryMode_OnCreateResponse(t *testing.T) {
	rig := seedModeRig(t)
	res := hostsReq(t, rig.r, "POST", rig.ownerTok, "/api/v1/credentials",
		`{"name":"NEW_GENERIC","type":"SECRET","value":"synthetic-value-0001","scope":"WORKSPACE"}`)
	if res.code != http.StatusCreated {
		t.Fatalf("create: %d %s", res.code, res.body)
	}
	var created credentialResponse
	if err := json.Unmarshal([]byte(res.body), &created); err != nil {
		t.Fatal(err)
	}
	if created.DeliveryMode == "" || created.DeliveryReason == "" || len(created.DeliveryConsumers) == 0 {
		t.Fatalf("create response mode = %q reason = %q consumers = %v", created.DeliveryMode, created.DeliveryReason, created.DeliveryConsumers)
	}
	if strings.Contains(res.body, "synthetic-value-0001") {
		t.Fatal("create response carries the value")
	}
}
