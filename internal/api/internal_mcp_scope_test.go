package api

// ${VAR} auto-resolution from MCP configs (matrix row A2) is scoped to the
// credentials the agent actually receives, ACTIVE only, and every resolved
// part passes the delivery gate before it is decrypted.

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// mcpScopeRig is a crew, an agent in it, and a second crew whose credential the
// agent must never reach through a ${VAR} reference.
func mcpScopeRig(t *testing.T) (h *InternalHandler, wsID, agentID string) {
	t.Helper()
	h, wsID, _, agentID = covCfg2Rig(t)
	return h, wsID, agentID
}

func TestAutoResolveMCP_UngrantedWorkspaceCredentialNotResolved(t *testing.T) {
	h, wsID, agentID := mcpScopeRig(t)
	// A credential of the workspace, matching the ${VAR} by name, granted to
	// nobody: the old workspace-wide `name LIKE` lookup handed it out.
	covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-foreign", "slack-bot-token-foreign", "SECRET", covEnc(t, "xoxb-foreign"), nil)
	cfg := `{"mcpServers":{"s":{"env":{"T":"${SLACK_BOT_TOKEN}"}}}}`
	out := h.autoResolveMCPCredentialsGated(context.Background(), agentID, wsID, nil, h.newRunDeliveryGate(agentID), cfg)
	for _, e := range out {
		if e.ID == "cred-foreign" || e.Value == "xoxb-foreign" {
			t.Fatalf("ungranted workspace credential resolved through ${VAR}: %+v", e)
		}
	}
}

func TestAutoResolveMCP_GrantedCredentialStillResolves(t *testing.T) {
	h, wsID, agentID := mcpScopeRig(t)
	covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-own", "slack-bot-token-own", "SECRET", covEnc(t, "xoxb-own"), nil)
	execOrFatal(t, h.db, `UPDATE credentials SET agent_delivery = 'exception' WHERE id = 'cred-own'`)
	// Granted under a name that is not the ${VAR}: the reference is what
	// bridges the two, which is the feature's reason to exist.
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('ac-own', ?, 'cred-own', 'SLACK_OWN', 1)`, agentID)
	cfg := `{"mcpServers":{"s":{"env":{"T":"${SLACK_BOT_TOKEN}"}}}}`
	g := h.newRunDeliveryGate(agentID)
	g.deliverV2 = true
	out := h.autoResolveMCPCredentialsGated(context.Background(), agentID, wsID, nil, g, cfg)
	found := false
	for _, e := range out {
		if e.EnvVar == "SLACK_BOT_TOKEN" && e.Value == "xoxb-own" {
			found = true
		}
	}
	if !found || g.err() != nil {
		t.Fatalf("granted credential not resolved: %+v err=%v", out, g.err())
	}
}

func TestAutoResolveMCP_PendingGrantedCredentialNotResolved(t *testing.T) {
	h, wsID, agentID := mcpScopeRig(t)
	covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-pend", "slack-bot-token-pend", "SECRET", covEnc(t, "pending_manifest"), nil)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('ac-pend', ?, 'cred-pend', 'SLACK_PEND', 1)`, agentID)
	execOrFatal(t, h.db, `UPDATE credentials SET status = 'PENDING' WHERE id = 'cred-pend'`)
	cfg := `{"mcpServers":{"s":{"env":{"T":"${SLACK_BOT_TOKEN}"}}}}`
	out := h.autoResolveMCPCredentialsGated(context.Background(), agentID, wsID, nil, h.newRunDeliveryGate(agentID), cfg)
	for _, e := range out {
		if e.ID == "cred-pend" {
			t.Fatalf("PENDING credential resolved through ${VAR}: %+v", e)
		}
	}
}

// A SEALED granted credential referenced by ${VAR} is refused before
// decryption with the flag OFF: the run fails naming it.
func TestAutoResolveMCP_SealedRefusedWithFlagOff(t *testing.T) {
	h, wsID, agentID := mcpScopeRig(t)
	covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-sealed", "slack-bot-token-sealed", "SECRET", covEnc(t, "xoxb-sealed"), nil)
	execOrFatal(t, h.db, `UPDATE credentials SET sensitivity = 'SEALED' WHERE id = 'cred-sealed'`)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('ac-sealed', ?, 'cred-sealed', 'SLACK_SEALED', 1)`, agentID)
	cfg := `{"mcpServers":{"s":{"env":{"T":"${SLACK_BOT_TOKEN}"}}}}`
	g := h.newRunDeliveryGate(agentID)
	out := h.autoResolveMCPCredentialsGated(context.Background(), agentID, wsID, nil, g, cfg)
	for _, e := range out {
		if e.Value == "xoxb-sealed" {
			t.Fatalf("SEALED value resolved: %+v", e)
		}
	}
	if err := g.err(); err == nil || !strings.Contains(err.Error(), "slack-bot-token-sealed") {
		t.Fatalf("err = %v, want a refusal naming slack-bot-token-sealed", err)
	}
}

// End to end through the resolver: an ungranted credential referenced from
// the crew MCP config never appears in the resolved config.
func TestResolve_MCPVarDoesNotReachUngrantedCredential(t *testing.T) {
	h, wsID, crewID, agentID := covCfg2Rig(t)
	covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-foreign", "github-token-foreign", "SECRET", covEnc(t, "ghp_foreign_value"), nil)
	blob := `{"mcpServers":{"gh":{"command":"npx","args":["-y","gh-mcp"],"env":{"GITHUB_TOKEN":"${GITHUB_TOKEN}"}}}}`
	execOrFatal(t, h.db, `UPDATE crews SET mcp_config_json = ? WHERE id = ?`, blob, crewID)
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "ghp_foreign_value") {
		t.Fatalf("ungranted credential reached the resolved config through ${GITHUB_TOKEN}")
	}
}

// The OAuth client secret is refresh material: with the flag ON a ${*_CLIENT_SECRET}
// reference is refused even for a granted OAuth credential with an exception.
func TestAutoResolveMCP_ClientSecretRefusedWithFlagOn(t *testing.T) {
	h, wsID, agentID := mcpScopeRig(t)
	covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-g", "google-oauth-abc", "OAUTH2", covEnc(t, "access"),
		map[string]string{"oauth_client_id": "cid", "oauth_client_secret_enc": covEnc(t, "client-secret-xyz")})
	execOrFatal(t, h.db, `UPDATE credentials SET agent_delivery = 'exception' WHERE id = 'cred-g'`)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('ac-g', ?, 'cred-g', 'GOOGLE_OAUTH', 1)`, agentID)
	cfg := `{"mcpServers":{"s":{"env":{"S":"${GOOGLE_CLIENT_SECRET}"}}}}`
	g := h.newRunDeliveryGate(agentID)
	g.deliverV2 = true
	out := h.autoResolveMCPCredentialsGated(context.Background(), agentID, wsID, nil, g, cfg)
	for _, e := range out {
		if e.Value == "client-secret-xyz" {
			t.Fatalf("client secret delivered to the agent env with delivery_v2 on: %+v", e)
		}
	}
}
