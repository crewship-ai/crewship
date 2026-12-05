package api

import (
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Security review 2, finding 10: with the gateway flag on, a credential bound
// to an SSE server is not delivered (the gateway does not serve SSE). The mode
// view says REFUSED with that reason, and the run path logs and audits it.

func TestCredentialDeliveryMode_SSEWithGatewayRefused(t *testing.T) {
	f := credentialModeFacts{Type: CredTypeAPIKey, MCPTransports: []string{"sse"}}
	m := computeCredentialDeliveryMode(f, true)
	if m.Mode != creddelivery.ModeRefused || m.Reason != reasonMCPGatewaySSE {
		t.Errorf("gateway on: %s/%s, want REFUSED/%s", m.Mode, m.Reason, reasonMCPGatewaySSE)
	}
	// Flag off the value goes to the agent's config as before.
	if m := computeCredentialDeliveryMode(f, false); m.Reason == reasonMCPGatewaySSE {
		t.Errorf("gateway off: %s/%s, want the agent-file decision", m.Mode, m.Reason)
	}
	// A streamable-http server stays PROTECTED.
	if m := computeCredentialDeliveryMode(credentialModeFacts{Type: CredTypeAPIKey, MCPTransports: []string{"streamable-http"}}, true); m.Mode != creddelivery.ModeProtected {
		t.Errorf("streamable-http: %s/%s, want PROTECTED", m.Mode, m.Reason)
	}
}

func TestMCPBindingDelivery_SSEWithGatewayAudited(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	h.SetMCPGatewayV1(true)
	seedBoundMCPCredential(t, h, wsID, agentID, "sse", "cr-mcp-sse", "sse-mcp-token", "API_KEY", "", "", gateCipher(t))
	spy := spyDecrypts(t)
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if got := mcpServersOf(t, rr.Body.Bytes())["srv-cr-mcp-sse"]["cred_token"]; got != nil && got != "" {
		t.Fatalf("cred_token = %v, want none", got)
	}
	assertNotOpened(t, spy, h.db, "cr-mcp-sse")
	rows := deliveryAuditRows(t, h.db, "cr-mcp-sse")
	if len(rows) != 1 || rows[0]["reason"] != reasonMCPGatewaySSE || rows[0]["outcome"] != "refused" {
		t.Errorf("audit = %v, want one refused/%s row", rows, reasonMCPGatewaySSE)
	}
}
