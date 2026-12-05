package api

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// Delegation / peer-query delivery (the sub-agent and peer-run loaders in
// assignments.go and query_handler.go). Same rules as the boot path: SEALED is
// refused with the flag off and fails the hand-over naming the credential;
// other refusals take effect only with delivery_v2; handle_only travels as a
// handle.

type delegationLoader func(t *testing.T, h *InternalHandler, agentID string) ([]orchestrator.Credential, error)

var delegationLoaders = map[string]delegationLoader{
	"assignment": func(t *testing.T, h *InternalHandler, agentID string) ([]orchestrator.Credential, error) {
		return NewAssignmentHandler(h.db, nil, nil, "tok", newTestLogger()).loadAgentCredentials(context.Background(), agentID)
	},
	"peer_query": func(t *testing.T, h *InternalHandler, agentID string) ([]orchestrator.Credential, error) {
		return NewQueryHandler(h.db, nil, nil, "tok", newTestLogger()).loadAgentCredentials(context.Background(), agentID)
	},
}

func withProcessDeliveryV2(t *testing.T, on bool) {
	t.Helper()
	prev := processCredentialDeliveryV2.Load()
	setProcessCredentialDeliveryV2(on)
	t.Cleanup(func() { setProcessCredentialDeliveryV2(prev) })
}

func credByID(creds []orchestrator.Credential, id string) (orchestrator.Credential, bool) {
	for _, c := range creds {
		if c.ID == id {
			return c, true
		}
	}
	return orchestrator.Credential{}, false
}

func TestDelegationDeliveryGate_SealedRefusedFlagOff(t *testing.T) {
	for name, load := range delegationLoaders {
		t.Run(name, func(t *testing.T) {
			withProcessDeliveryV2(t, false)
			h, wsID, _, agentID := covCfg2Rig(t)
			seedRunCredential(t, h, wsID, agentID, "cr-d-sealed", "prod-db-password", "DB_PASSWORD", "GENERIC_SECRET", "NONE", "SEALED", false, credAgentDeliveryException)
			creds, err := load(t, h, agentID)
			if err == nil || !strings.Contains(err.Error(), "prod-db-password") || strings.Contains(err.Error(), gateRunPlaintext) {
				t.Fatalf("err = %v, want a refusal naming prod-db-password", err)
			}
			for _, c := range creds {
				if c.PlainValue == gateRunPlaintext {
					t.Fatalf("SEALED value handed over: %+v", c)
				}
			}
		})
	}
}

func TestDelegationDeliveryGate_PlainFlagOffDeliveredFlagOnRefused(t *testing.T) {
	for name, load := range delegationLoaders {
		t.Run(name, func(t *testing.T) {
			h, wsID, _, agentID := covCfg2Rig(t)
			seedRunCredential(t, h, wsID, agentID, "cr-d-plain", "gh-pat", "GH_TOKEN", "GENERIC_SECRET", "GITHUB", "", false, "")
			withProcessDeliveryV2(t, false)
			creds, err := load(t, h, agentID)
			if c, _ := credByID(creds, "cr-d-plain"); err != nil || c.PlainValue != gateRunPlaintext {
				t.Fatalf("flag off: (%+v, %v), want the value for compatibility", c, err)
			}
			withProcessDeliveryV2(t, true)
			_, err = load(t, h, agentID)
			if err == nil || !strings.Contains(err.Error(), "gh-pat") {
				t.Fatalf("flag on: err = %v, want a refusal naming gh-pat", err)
			}
		})
	}
}

// A delegated sub-agent runs with the crew sidecar (SkipSidecar=false), so its
// LLM key stays there. A peer query has no sidecar path: see
// TestPeerQueryDeliveryGate_SidecarKeyDecidedForAgentEnv.
func TestDelegationDeliveryGate_SidecarKeyAndHandleOnlyUnaffected(t *testing.T) {
	for name, load := range delegationLoaders {
		if name == "peer_query" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			withProcessDeliveryV2(t, true)
			h, wsID, _, agentID := covCfg2Rig(t)
			seedRunCredential(t, h, wsID, agentID, "cr-d-llm", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "SEALED", false, "")
			seedRunCredential(t, h, wsID, agentID, "cr-d-handle", "deploy-key", "DEPLOY_KEY", "GENERIC_SECRET", "NONE", "", true, "")
			creds, err := load(t, h, agentID)
			if err != nil {
				t.Fatal(err)
			}
			if c, ok := credByID(creds, "cr-d-llm"); !ok || c.PlainValue != gateRunPlaintext {
				t.Errorf("sidecar key = %+v, want delivered", c)
			}
			if c, ok := credByID(creds, "cr-d-handle"); !ok || c.PlainValue != "" || !c.HandleOnly {
				t.Errorf("handle-only = %+v (present %v), want a handle without value", c, ok)
			}
		})
	}
}

// Security review 4, finding 2: a peer query runs the queried agent without a
// sidecar path, so its LLM key would land in that agent's env. The API decides
// it as agent_env BEFORE decrypting: SEALED is refused whatever the flag;
// without an exception the key is warned and audited with delivery_v2 off and
// refused with it on; an exception is delivered and audited as one.
func TestPeerQueryDeliveryGate_SidecarKeyDecidedForAgentEnv(t *testing.T) {
	load := delegationLoaders["peer_query"]
	t.Run("sealed_refused_flag_off", func(t *testing.T) {
		withProcessDeliveryV2(t, false)
		h, wsID, _, agentID := covCfg2Rig(t)
		seedRunCredential(t, h, wsID, agentID, "pq-sealed", "anthropic-sealed", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "SEALED", false, "")
		creds, err := load(t, h, agentID)
		if err == nil || !strings.Contains(err.Error(), "anthropic-sealed") {
			t.Fatalf("err = %v, want a refusal naming anthropic-sealed", err)
		}
		if len(creds) != 0 {
			t.Fatalf("creds = %+v, want none", creds)
		}
		rows := deliveryAuditRows(t, h.db, "pq-sealed")
		if len(rows) != 1 || rows[0]["outcome"] != "refused" || rows[0]["consumer"] != "agent_env" {
			t.Errorf("audit = %v, want one refused agent_env row", rows)
		}
	})
	t.Run("plain_warned_and_audited_flag_off", func(t *testing.T) {
		withProcessDeliveryV2(t, false)
		h, wsID, _, agentID := covCfg2Rig(t)
		seedRunCredential(t, h, wsID, agentID, "pq-plain", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "", false, "")
		creds, err := load(t, h, agentID)
		if c, _ := credByID(creds, "pq-plain"); err != nil || c.PlainValue != gateRunPlaintext {
			t.Fatalf("flag off: (%+v, %v), want the value for compatibility", c, err)
		}
		rows := deliveryAuditRows(t, h.db, "pq-plain")
		if len(rows) != 1 || rows[0]["outcome"] != "warned" || rows[0]["consumer"] != "agent_env" || rows[0]["purpose"] != purposePeerQuery {
			t.Errorf("audit = %v, want one warned agent_env peer_query row", rows)
		}
	})
	t.Run("plain_refused_flag_on", func(t *testing.T) {
		withProcessDeliveryV2(t, true)
		h, wsID, _, agentID := covCfg2Rig(t)
		seedRunCredential(t, h, wsID, agentID, "pq-plain", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "", false, "")
		if _, err := load(t, h, agentID); err == nil || !strings.Contains(err.Error(), "anthropic") {
			t.Fatalf("flag on: err = %v, want a refusal naming anthropic", err)
		}
	})
	t.Run("exception_delivered_flag_on", func(t *testing.T) {
		withProcessDeliveryV2(t, true)
		h, wsID, _, agentID := covCfg2Rig(t)
		seedRunCredential(t, h, wsID, agentID, "pq-exc", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "", false, credAgentDeliveryException)
		creds, err := load(t, h, agentID)
		if c, _ := credByID(creds, "pq-exc"); err != nil || c.PlainValue != gateRunPlaintext {
			t.Fatalf("(%+v, %v), want the excepted value", c, err)
		}
		rows := deliveryAuditRows(t, h.db, "pq-exc")
		if len(rows) != 1 || rows[0]["outcome"] != "exception" {
			t.Errorf("audit = %v, want one exception row", rows)
		}
	})
}

// Security review 4, findings 5 and 6: a hand-over re-decides a value by its
// shape once it is open, like the main resolve, for every type.
//
// Delegation: a SEALED "API key" whose marker is not classified yet and whose
// value is a Claude setup-token is refused (the sub-agent's orchestrator would
// write it to CLAUDE_CODE_OAUTH_TOKEN), and the marker is recorded.
func TestDelegationDeliveryGate_UnclassifiedSetupTokenRecheckedAfterOpen(t *testing.T) {
	withProcessDeliveryV2(t, false)
	h, wsID, _, agentID := covCfg2Rig(t)
	seedShapedCredential(t, h, wsID, agentID, "ho-shaped", "shaped-key", "API_KEY", "ANTHROPIC", "SEALED")
	creds, err := delegationLoaders["assignment"](t, h, agentID)
	if err == nil || !strings.Contains(err.Error(), "shaped-key") || strings.Contains(err.Error(), shapedSetupToken) {
		t.Fatalf("err = %v, want a refusal naming shaped-key without its value", err)
	}
	for _, c := range creds {
		if c.PlainValue == shapedSetupToken {
			t.Fatalf("setup-token handed over: %+v", c)
		}
	}
	if s := valueShapeOf(t, h.db, "ho-shaped"); s.String != creddelivery.ValueShapeClaudeSetupToken {
		t.Errorf("marker not recorded after open: %v", s)
	}
}

// Peer query: a SECRET holding a setup-token is decided as the long-lived
// token of D6 (warned and audited as such with the flag off), not as a plain
// secret, and its marker is recorded.
func TestPeerQueryDeliveryGate_SecretSetupTokenDecidedByShape(t *testing.T) {
	withProcessDeliveryV2(t, false)
	h, wsID, _, agentID := covCfg2Rig(t)
	seedShapedCredential(t, h, wsID, agentID, "pq-shaped", "shaped-secret", "SECRET", "", "")
	if _, err := delegationLoaders["peer_query"](t, h, agentID); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range deliveryAuditRows(t, h.db, "pq-shaped") {
		if r["reason"] == creddelivery.ReasonLongLivedTokenNoException && r["outcome"] == "warned" {
			found = true
		}
	}
	if !found {
		t.Errorf("audit = %v, want a warned %s row", deliveryAuditRows(t, h.db, "pq-shaped"), creddelivery.ReasonLongLivedTokenNoException)
	}
	if s := valueShapeOf(t, h.db, "pq-shaped"); s.String != creddelivery.ValueShapeClaudeSetupToken {
		t.Errorf("marker not recorded after open: %v", s)
	}
}

// seedShapedCredential grants the agent a credential whose value is a Claude
// setup-token and whose marker is not classified yet.
func seedShapedCredential(t *testing.T, h *InternalHandler, wsID, agentID, id, name, credType, provider, sensitivity string) {
	t.Helper()
	enc, err := encryption.Encrypt(shapedSetupToken)
	if err != nil {
		t.Fatal(err)
	}
	if sensitivity == "" {
		sensitivity = "STANDARD"
	}
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity)
		VALUES (?, ?, ?, ?, ?, ?, 'ACTIVE', 'test-user-id', ?)`, id, wsID, name, enc, credType, provider, sensitivity)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES (?, ?, ?, 'CLAUDE_TOKEN', 1)`, "ac-"+id, agentID, id)
}
