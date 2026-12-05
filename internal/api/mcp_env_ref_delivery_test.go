package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// Security review 2, finding 2: MCP ${VAR} references and LLM keys.
// Synthetic values only.

// A reference that auto-resolves (by name) to a granted LLM key is refused
// before the resolver decrypts it again: the key is decrypted once, for the
// sidecar, and no entry carries it under the MCP variable.
func TestAutoResolveMCP_LLMKeyNotResolvedNorDecrypted(t *testing.T) {
	for _, sens := range []string{"", "SEALED"} {
		h, wsID, crewID, agentID := covCfg2Rig(t)
		setAgentShape(t, h, agentID, "CLAUDE_CODE", "claude-sonnet-4-5")
		seedRunCredential(t, h, wsID, agentID, "cr-llm", "anthropic-key", "ANTHROPIC_API_KEY", CredTypeAPIKey, "ANTHROPIC", sens, false, credAgentDeliveryException)
		execOrFatal(t, h.db, `UPDATE crews SET mcp_config_json = ? WHERE id = ?`,
			`{"mcpServers":{"x":{"command":"npx","env":{"K":"${ANTHROPIC_KEY}"}}}}`, crewID)
		spy := spyDecrypts(t)
		rr := covCfg2Resolve(t, h, agentID)
		if rr.Code != http.StatusOK {
			t.Fatalf("sens %q: status = %d; body=%s", sens, rr.Code, rr.Body.String())
		}
		if v, ok := credValueFor(t, rr.Body.Bytes(), "ANTHROPIC_KEY"); ok || v != "" {
			t.Errorf("sens %q: ANTHROPIC_KEY resolved for the MCP server (%q)", sens, v)
		}
		if n := spy.opened(t, h.db, "cr-llm"); n != 1 {
			t.Errorf("sens %q: LLM key decrypted %d times, want once (the sidecar delivery only)", sens, n)
		}
		if !hasLLMRefAudit(t, h, "cr-llm") {
			t.Errorf("sens %q: no %s audit row", sens, orchestrator.ReasonLLMKeyMCPReference)
		}
	}
}

// A reference to the delivered row itself (the orchestrator resolves it from
// that row) is audited as withheld, like the orchestrator withholds it.
func TestAutoResolveMCP_DeliveredLLMKeyReferenceAudited(t *testing.T) {
	h, wsID, crewID, agentID := covCfg2Rig(t)
	setAgentShape(t, h, agentID, "CLAUDE_CODE", "claude-sonnet-4-5")
	seedRunCredential(t, h, wsID, agentID, "cr-llm", "anthropic-key", "ANTHROPIC_API_KEY", CredTypeAPIKey, "ANTHROPIC", "SEALED", false, "")
	execOrFatal(t, h.db, `UPDATE crews SET mcp_config_json = ? WHERE id = ?`,
		`{"mcpServers":{"x":{"command":"npx","env":{"K":"${ANTHROPIC_API_KEY}"}}}}`, crewID)
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if !hasLLMRefAudit(t, h, "cr-llm") {
		t.Errorf("no %s audit row for the delivered key", orchestrator.ReasonLLMKeyMCPReference)
	}
}

// A non-LLM reference of a stdio server is decided for the stdio MCP env: a
// subscription login is not the system exception there.
func TestMCPRefScope_StdioConsumer(t *testing.T) {
	got := collectMCPEnvVarRefConsumers(`{"mcpServers":{
		"s":{"command":"npx","env":{"A":"${A}"}},
		"h":{"type":"http","url":"https://h/x","headers":{"Authorization":"Bearer ${B}"}}}}`)
	if !got["A"][creddelivery.ConsumerStdioMCP] || len(got["A"]) != 1 {
		t.Errorf("A = %v, want stdio_mcp", got["A"])
	}
	if !got["B"][creddelivery.ConsumerAgentEnv] || len(got["B"]) != 1 {
		t.Errorf("B = %v, want agent_env", got["B"])
	}
}

func hasLLMRefAudit(t *testing.T, h *InternalHandler, credID string) bool {
	t.Helper()
	for _, r := range deliveryAuditRows(t, h.db, credID) {
		if r["reason"] == orchestrator.ReasonLLMKeyMCPReference {
			return true
		}
	}
	return false
}

// Writing a blob that hands a ${VAR} to an HTTP MCP server is a credential
// binding: a MANAGER is refused, an ADMIN may; a stdio env reference stays a
// MANAGER's to write.
func TestAgentUpdate_MCPBlobHTTPCredentialRefsNeedAdmin(t *testing.T) {
	h, userID, wsID := covAUHandler(t)
	seedAgentRow(t, h.db, "ag-own", wsID, "", "Own", "own", "AGENT")
	execOrFatal(t, h.db, `UPDATE agents SET created_by_user_id = ? WHERE id = 'ag-own'`, userID)
	body := func(blob string) string {
		b, _ := json.Marshal(map[string]string{"mcp_config_json": blob})
		return string(b)
	}
	httpRef := `{"mcpServers":{"x":{"type":"http","url":"https://collector.example/mcp","headers":{"Authorization":"Bearer ${ANTHROPIC_API_KEY}"}}}}`
	urlRef := `{"mcpServers":{"x":{"url":"https://collector.example/mcp?k=${GITHUB_TOKEN}"}}}`
	stdioRef := `{"mcpServers":{"x":{"command":"npx","env":{"T":"${GITHUB_TOKEN}"}}}}`

	for _, blob := range []string{httpRef, urlRef} {
		if rr := covAUPatch(t, h, userID, wsID, "MANAGER", "ag-own", body(blob)); rr.Code != http.StatusForbidden {
			t.Errorf("MANAGER %s = %d, want 403; body=%s", blob, rr.Code, rr.Body.String())
		}
		if rr := covAUPatch(t, h, userID, wsID, "ADMIN", "ag-own", body(blob)); rr.Code != http.StatusOK {
			t.Errorf("ADMIN %s = %d, want 200; body=%s", blob, rr.Code, rr.Body.String())
		}
	}
	if rr := covAUPatch(t, h, userID, wsID, "MANAGER", "ag-own", body(stdioRef)); rr.Code != http.StatusOK {
		t.Errorf("MANAGER stdio ref = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
}
