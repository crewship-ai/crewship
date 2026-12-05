package api

import (
	"context"
	"strings"
	"testing"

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

func TestDelegationDeliveryGate_SidecarKeyAndHandleOnlyUnaffected(t *testing.T) {
	for name, load := range delegationLoaders {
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
