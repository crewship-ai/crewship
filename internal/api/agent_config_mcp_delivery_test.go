package api

// Delivery gate on the MCP side of the run resolver (matrix rows A3–A5):
// credentials bound to MCP servers, OAuth access tokens and the default
// Composio key, plus the delivery metadata the orchestrator's Decide needs.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// seedBoundMCPCredential creates a workspace MCP server with the given
// transport and binds the agent to it with a credential (not granted through
// agent_credentials: an MCP binding is its own delivery path).
func seedBoundMCPCredential(t *testing.T, h *InternalHandler, wsID, agentID, transport, credID, credName, credType, sensitivity, agentDelivery, cipher string) {
	t.Helper()
	if sensitivity == "" {
		sensitivity = "STANDARD"
	}
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity, handle_only, agent_delivery)
		VALUES (?, ?, ?, ?, ?, 'NONE', 'ACTIVE', 'test-user-id', ?, 0, ?)`, credID, wsID, credName, cipher, credType, sensitivity, agentDelivery)
	endpoint, command := "https://mcp.example.com/mcp", ""
	if transport == "stdio" {
		endpoint, command = "", "npx"
	}
	covCfgSeedWSServer(t, h.db, "srv-"+credID, wsID, "srv-"+credID, transport, endpoint, command, "", "")
	covCfgBindServer(t, h.db, "bind-"+credID, agentID, "srv-"+credID, "workspace", credID, "bearer", "TOKEN", 1)
}

func gateCipher(t *testing.T) string {
	t.Helper()
	v, err := encryption.Encrypt(gateRunPlaintext)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// mcpServersOf decodes the resolved mcp_servers into raw maps so the test
// sees exactly the JSON field names the orchestrator decodes.
func mcpServersOf(t *testing.T, body []byte) map[string]map[string]any {
	t.Helper()
	var resp struct {
		MCPServers []map[string]any `json:"mcp_servers"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := map[string]map[string]any{}
	for _, s := range resp.MCPServers {
		name, _ := s["name"].(string)
		out[name] = s
	}
	return out
}

// A SEALED credential bound to an HTTP MCP server would land in the agent's
// .mcp.json: refused with the flag OFF, run fails naming it.
func TestMCPBindingDelivery_SealedRefusesRunWithFlagOff(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-sealed", "sealed-mcp-token", "API_KEY", "SEALED", credAgentDeliveryException, gateCipher(t))
	rr := covCfg2Resolve(t, h, agentID)
	assertRunRefused(t, rr.Code, rr.Body.String(), "sealed-mcp-token")
}

// Flag OFF: a plain bound credential keeps today's behaviour (token sent) and
// is audited as warned; flag ON: the run is refused naming it.
func TestMCPBindingDelivery_PlainWarnedFlagOffRefusedFlagOn(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-plain", "plain-mcp-token", "API_KEY", "", "", gateCipher(t))
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("flag off: status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if got := mcpServersOf(t, rr.Body.Bytes())["srv-cr-mcp-plain"]["cred_token"]; got != gateRunPlaintext {
		t.Fatalf("flag off: cred_token = %v, want the value for compatibility", got)
	}
	rows := deliveryAuditRows(t, h.db, "cr-mcp-plain")
	if len(rows) != 1 || rows[0]["outcome"] != "warned" || rows[0]["consumer"] != string(creddelivery.ConsumerAgentFile) {
		t.Errorf("flag off audit = %v, want one warned/AGENT_FILE row", rows)
	}

	h.SetCredentialDeliveryV2(true)
	rr = covCfg2Resolve(t, h, agentID)
	assertRunRefused(t, rr.Code, rr.Body.String(), "plain-mcp-token")
}

// The bound credential's delivery metadata rides each MCP server entry under
// the exact field names the orchestrator decodes (chatbridge).
func TestMCPBindingDelivery_EmitsCredentialMetadata(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-meta", "meta-mcp-token", "API_KEY", "", credAgentDeliveryException, gateCipher(t))
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	srv := mcpServersOf(t, rr.Body.Bytes())["srv-cr-mcp-meta"]
	want := map[string]any{
		"cred_id": "cr-mcp-meta", "cred_credential_type": "API_KEY", "cred_sensitivity": "STANDARD",
		"cred_agent_delivery_exception": true,
	}
	for k, v := range want {
		if srv[k] != v {
			t.Errorf("%s = %v, want %v (entry %v)", k, srv[k], v, srv)
		}
	}
	if _, ok := srv["cred_handle_only"]; ok {
		t.Errorf("cred_handle_only present for a non-handle credential: %v", srv)
	}
}

// MCP gateway v1: an HTTP server's credential is fetched by the gateway, so
// the run path never decrypts it — proven with ciphertext that cannot decrypt
// and a SEALED credential, which would otherwise refuse the run. The metadata
// still travels so the gateway knows which credential to fetch.
func TestMCPBindingDelivery_GatewayV1HTTPNotDecrypted(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	h.SetMCPGatewayV1(true)
	h.SetCredentialDeliveryV2(true)
	seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-gw", "gw-mcp-token", "API_KEY", "SEALED", "", "not-ciphertext")
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	srv, ok := mcpServersOf(t, rr.Body.Bytes())["srv-cr-mcp-gw"]
	if !ok {
		t.Fatalf("gateway server missing from the resolved config")
	}
	if _, has := srv["cred_token"]; has {
		t.Fatalf("cred_token sent for a gateway-fetched credential: %v", srv)
	}
	if srv["cred_id"] != "cr-mcp-gw" || srv["cred_sensitivity"] != "SEALED" {
		t.Errorf("metadata = %v, want cred_id and SEALED sensitivity", srv)
	}
	if rows := deliveryAuditRows(t, h.db, "cr-mcp-gw"); len(rows) != 0 {
		t.Errorf("audit = %v, want none for a gateway-held credential", rows)
	}
}

// MCP gateway v1 does not cover stdio servers: their credential still lands in
// the agent container, so a SEALED one still refuses the run.
func TestMCPBindingDelivery_GatewayV1StdioStillRefused(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	h.SetMCPGatewayV1(true)
	seedBoundMCPCredential(t, h, wsID, agentID, "stdio", "cr-mcp-stdio", "stdio-mcp-token", "API_KEY", "SEALED", "", gateCipher(t))
	rr := covCfg2Resolve(t, h, agentID)
	assertRunRefused(t, rr.Code, rr.Body.String(), "stdio-mcp-token")
	rows := deliveryAuditRows(t, h.db, "cr-mcp-stdio")
	if len(rows) != 1 || rows[0]["consumer"] != string(creddelivery.ConsumerStdioMCP) {
		t.Errorf("audit = %v, want one STDIO_MCP refusal", rows)
	}
}

// Every delivered run credential carries sensitivity and the admin exception
// under the field names the orchestrator decodes.
func TestRunCredentialEntries_CarryDeliveryMetadata(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedRunCredential(t, h, wsID, agentID, "cr-meta", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "SEALED", false, credAgentDeliveryException)
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Credentials []map[string]any `json:"credentials"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Credentials {
		if c["id"] == "cr-meta" {
			if c["sensitivity"] != "SEALED" || c["agent_delivery_exception"] != true {
				t.Fatalf("entry = %v, want sensitivity SEALED and agent_delivery_exception true", c)
			}
			return
		}
	}
	t.Fatalf("credential cr-meta missing: %v", resp.Credentials)
}

// OAuth access token injection (A3): a SEALED OAuth credential's token is
// refused before decryption and the run error names it; an excepted one is
// delivered and carries its metadata.
func TestOAuthAccessTokenDelivery_SealedRefusedExceptionDelivered(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity, agent_delivery)
		VALUES ('cr-oa-sealed', ?, 'google-sealed', 'not-ciphertext', 'OAUTH2', 'NONE', 'ACTIVE', 'test-user-id', 'SEALED', 'exception')`, wsID)
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity, agent_delivery)
		VALUES ('cr-oa-exc', ?, 'google-exc', ?, 'OAUTH2', 'NONE', 'ACTIVE', 'test-user-id', 'STANDARD', 'exception')`, wsID, gateCipher(t))
	req := httptest.NewRequest("GET", "/", nil)
	in := []mcpCredEntry{
		{ID: "cr-oa-sealed", EnvVar: "GOOGLE_CLIENT_ID", Type: "OAUTH2", Value: "cid"},
		{ID: "cr-oa-exc", EnvVar: "OTHER_CLIENT_ID", Type: "OAUTH2", Value: "cid"},
	}
	g := h.newRunDeliveryGate(agentID)
	g.deliverV2 = true
	out := h.resolveOAuthAccessTokensGated(req, agentID, in, g)
	var gotExc *mcpCredEntry
	for i, e := range out {
		if e.EnvVar == "_OAUTH_ACCESS_TOKEN:cr-oa-sealed" {
			t.Fatalf("SEALED OAuth access token delivered: %+v", e)
		}
		if e.EnvVar == "_OAUTH_ACCESS_TOKEN:cr-oa-exc" {
			gotExc = &out[i]
		}
	}
	if gotExc == nil || gotExc.Value != gateRunPlaintext || !gotExc.AgentDeliveryException || gotExc.Sensitivity != "STANDARD" {
		t.Fatalf("excepted OAuth token = %+v, want delivered with metadata", gotExc)
	}
	if err := g.err(); err == nil || !strings.Contains(err.Error(), "google-sealed") || strings.Contains(err.Error(), "google-exc") {
		t.Fatalf("err = %v, want a refusal naming google-sealed only", err)
	}
}

// Default Composio key (A5), outside the gateway: with delivery_v2 on and no
// exception the managed key would sit in the agent's MCP config, so the
// connector is dropped — withheld, never a run failure.
func TestComposioDefaultKey_WithheldWithFlagOn(t *testing.T) {
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	h := covCfgHandler(db)
	h.SetComposioDefaultConnector(true, "https://base.example.com")
	h.SetCredentialDeliveryV2(true)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	agentID := seedAgentRow(t, db, "agCmp", wsID, "", "Cmp", "cmp", "AGENT")
	dcSeedDefaults(t, db, wsID, "user-x", "mcp_x")
	covCfgEncCred(t, db, wsID, userID, "mkc", composioManagedKeyName, "API_KEY", "", "ak_live")
	mustExec(t, db, `UPDATE composio_settings SET managed_credential_id='mkc' WHERE workspace_id=?`, wsID)
	req := httptest.NewRequest("GET", "/", nil)
	g := h.newRunDeliveryGate(agentID)
	if _, ok := h.buildDefaultComposioEntryGated(req, agentID, wsID, "mcp_x", "user-x", g); ok {
		t.Fatalf("managed key delivered to the agent config with delivery_v2 on")
	}
	if err := g.err(); err != nil {
		t.Fatalf("withheld default connector failed the run: %v", err)
	}
	rows := deliveryAuditRows(t, db, "mkc")
	if len(rows) != 1 || rows[0]["outcome"] != "withheld" {
		t.Errorf("audit = %v, want one withheld row", rows)
	}
}

// Default Composio key with MCP gateway v1: the gateway fetches it by cred_id,
// the run path never decrypts it and does not refuse it.
func TestComposioDefaultKey_GatewayV1NotDecrypted(t *testing.T) {
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	h := covCfgHandler(db)
	h.SetComposioDefaultConnector(true, "https://base.example.com")
	h.SetMCPGatewayV1(true)
	h.SetCredentialDeliveryV2(true)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	agentID := seedAgentRow(t, db, "agCmpGw", wsID, "", "Cmp", "cmpgw", "AGENT")
	dcSeedDefaults(t, db, wsID, "user-x", "mcp_x")
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by)
		VALUES ('mkc', ?, ?, 'not-ciphertext', 'API_KEY', 'NONE', 'ACTIVE', ?)`, wsID, composioManagedKeyName, userID)
	mustExec(t, db, `UPDATE composio_settings SET managed_credential_id='mkc' WHERE workspace_id=?`, wsID)
	req := httptest.NewRequest("GET", "/", nil)
	g := h.newRunDeliveryGate(agentID)
	e, ok := h.buildDefaultComposioEntryGated(req, agentID, wsID, "mcp_x", "user-x", g)
	if !ok || e.CredToken != "" || e.CredID != "mkc" {
		t.Fatalf("entry = %+v ok=%v, want the connector with cred_id and no token", e, ok)
	}
	if err := g.err(); err != nil {
		t.Fatal(err)
	}
}

// The rollout flags reach the internal handler from config; nil config leaves
// both off (today's behaviour).
func TestInternalHandler_ApplyCredentialsConfig(t *testing.T) {
	prevProc, prevPipe := processCredentialDeliveryV2.Load(), pipeline.CredentialDeliveryV2()
	t.Cleanup(func() {
		setProcessCredentialDeliveryV2(prevProc)
		pipeline.SetCredentialDeliveryV2(prevPipe)
	})
	h := &InternalHandler{}
	h.applyCredentialsConfig(nil)
	if h.credDeliveryV2.Load() || h.mcpGatewayV1.Load() {
		t.Fatalf("nil config armed a flag")
	}
	h.applyCredentialsConfig(&config.CredentialsConfig{DeliveryV2: true, MCPGatewayV1: true})
	if !h.credDeliveryV2.Load() || !h.mcpGatewayV1.Load() {
		t.Fatalf("flags not applied: v2=%v gw=%v", h.credDeliveryV2.Load(), h.mcpGatewayV1.Load())
	}
	if g := h.newRunDeliveryGate("a"); !g.deliverV2 {
		t.Fatalf("run gate does not see delivery_v2")
	}
	if !processCredentialDeliveryV2.Load() || !pipeline.CredentialDeliveryV2() {
		t.Fatalf("process-wide delivery_v2 not applied (crew service / delegation / routines)")
	}
}
