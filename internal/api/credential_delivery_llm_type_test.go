package api

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// Security review 2, finding 3: a file- or env-delivered type named like an LLM
// key is the agent's, not the sidecar's. Synthetic values only.

var fileDeliveredTypes = []string{
	CredTypeSecret, CredTypeGenericSecret, CredTypeCLIToken, CredTypeUserPass, CredTypeSSHKey, CredTypeCertificate,
}

// Invariant: for every credential type × LLM naming, the gate's consumer is
// sidecar_proxy only for a type the orchestrator delivers through the sidecar
// alone (orchestrator.SidecarHeldType, itself checked against every agent
// channel in internal/orchestrator), and the mode view agrees.
func TestAgentRunConsumer_TypeAwareLLMClassification(t *testing.T) {
	namings := []struct{ env, provider string }{
		{"OPENAI_API_KEY", ""},
		{"OPENAI_API_KEY", "OPENAI"},
		{"MY_SCRIPT_KEY", "ANTHROPIC"},
		{"GEMINI_API_KEY", "GOOGLE"},
	}
	for typ := range validCredentialTypes {
		switch typ {
		case CredTypeProviderLogin, CredTypeAICLIToken, CredTypeOAuth2:
			continue // logins and OAuth have their own classification
		}
		for _, n := range namings {
			d := deliveredCredential{ID: "c", Type: typ, Provider: n.provider, EnvVar: n.env}
			got := agentRunConsumer(d, agentRunShape{CLIAdapter: "CLAUDE_CODE", LLMModel: "claude-sonnet-4-5"})
			if (got == creddelivery.ConsumerSidecarProxy) != orchestrator.SidecarHeldType(typ) {
				t.Errorf("%s %s/%s: consumer = %s, sidecar-held type = %v", typ, n.env, n.provider, got, orchestrator.SidecarHeldType(typ))
			}
			f := credentialModeFacts{Type: typ, Provider: n.provider, EnvVars: []string{n.env}, DirectDelivery: true}
			if m := primaryAgentConsumer(f); (m == creddelivery.ConsumerSidecarProxy) != orchestrator.SidecarHeldType(typ) {
				t.Errorf("mode view %s %s/%s: consumer = %s", typ, n.env, n.provider, m)
			}
		}
	}
}

// The mode view shows a SEALED GENERIC_SECRET named OPENAI_API_KEY as REFUSED,
// not PROTECTED.
func TestCredentialDeliveryMode_SealedFileSecretNamedLikeLLMKey(t *testing.T) {
	for _, typ := range fileDeliveredTypes {
		f := credentialModeFacts{Type: typ, Provider: "OPENAI", Sensitivity: "SEALED", EnvVars: []string{"OPENAI_API_KEY"}, DirectDelivery: true,
			Runs: []credentialModeRun{{EnvVar: "OPENAI_API_KEY", Shape: agentRunShape{CLIAdapter: "CLAUDE_CODE"}}}}
		m := computeCredentialDeliveryMode(f, false)
		if m.Mode != creddelivery.ModeRefused || m.Reason != creddelivery.ReasonSealedAgent {
			t.Errorf("%s: %s/%s via %s, want REFUSED/%s", typ, m.Mode, m.Reason, m.Consumer, creddelivery.ReasonSealedAgent)
		}
	}
}

// End to end: the run boot set refuses a SEALED GENERIC_SECRET named
// OPENAI_API_KEY before decrypting it (flag off: SEALED is always enforced),
// and still delivers a SEALED API_KEY of the same name to the sidecar.
func TestResolveDeliveryGate_SealedFileSecretNamedLikeLLMKeyNotDecrypted(t *testing.T) {
	for _, typ := range fileDeliveredTypes {
		t.Run(typ, func(t *testing.T) {
			h, wsID, _, agentID := covCfg2Rig(t)
			setAgentShape(t, h, agentID, "CLAUDE_CODE", "claude-sonnet-4-5")
			seedRunCredential(t, h, wsID, agentID, "cr-typed", "openai-as-"+typ, "OPENAI_API_KEY", typ, "OPENAI", "SEALED", false, "")
			spy := spyDecrypts(t)
			rr := covCfg2Resolve(t, h, agentID)
			assertRunRefused(t, rr.Code, rr.Body.String(), "openai-as-"+typ)
			assertNotOpened(t, spy, h.db, "cr-typed")
			rows := deliveryAuditRows(t, h.db, "cr-typed")
			if len(rows) != 1 || rows[0]["reason"] != creddelivery.ReasonSealedAgent || rows[0]["consumer"] == string(creddelivery.ConsumerSidecarProxy) {
				t.Errorf("audit = %v, want one agent-side %s refusal", rows, creddelivery.ReasonSealedAgent)
			}
		})
	}

	h, wsID, _, agentID := covCfg2Rig(t)
	setAgentShape(t, h, agentID, "CLAUDE_CODE", "claude-sonnet-4-5")
	seedRunCredential(t, h, wsID, agentID, "cr-key", "openai-api-key", "OPENAI_API_KEY", CredTypeAPIKey, "OPENAI", "SEALED", false, "")
	spy := spyDecrypts(t)
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != 200 {
		t.Fatalf("API_KEY positive control: status = %d; body=%s", rr.Code, rr.Body.String())
	}
	assertOpened(t, spy, h.db, "cr-key")
}
