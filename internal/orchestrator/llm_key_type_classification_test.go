package orchestrator

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credpolicy"
)

// Security review 2, finding 3: the LLM classification must look at the
// credential type. A SECRET, GENERIC_SECRET, CLI_TOKEN, ... named like an LLM
// key is written to /secrets (and some to env) whatever the sidecar does, so
// it is never sidecar-held. Synthetic values only.

const typedLLMValue = "sk-openai-typed-synthetic-0003"

var credpolicyTypes = []string{
	"SECRET", "GENERIC_SECRET", "CLI_TOKEN", "USERPASS", "SSH_KEY", "CERTIFICATE",
	"API_KEY", "ENDPOINT_URL", "AI_CLI_TOKEN", "PROVIDER_LOGIN", "OAUTH2",
}

// reachesAgent reports whether any agent-facing channel of a Claude Code run
// with the sidecar carries cred's value: the env builder, the /secrets file
// plan or the native file aliases, with Keeper on or off.
func reachesAgent(t *testing.T, cred Credential) bool {
	t.Helper()
	for _, keeper := range []bool{false, true} {
		req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: "CLAUDE_CODE", LLMModel: "claude-sonnet-4-5", Credentials: []Credential{cred}}
		if envHas(BuildEnvVarsSidecar(req, keeper), cred.PlainValue) {
			return true
		}
		specs, aliases, _, err := buildCredFilePlan([]Credential{cred}, "/secrets/fixture", keeper)
		if err != nil {
			t.Fatalf("%s: file plan: %v", cred.Type, err)
		}
		for _, s := range specs {
			if strings.Contains(s.Value, cred.PlainValue) {
				return true
			}
		}
		if envHas(aliases, cred.PlainValue) {
			return true
		}
	}
	return false
}

// Invariant: for every credpolicy type and every way of naming an LLM key, the
// orchestrator calls a credential sidecar-held (the API's sidecar_proxy, mirrored
// by proxyClassifiedKey) only when no agent channel of a sidecar run carries it.
func TestLLMKeyClassification_SidecarHeldOnlyWhenNoAgentChannel(t *testing.T) {
	namings := []struct{ env, provider string }{
		{"OPENAI_API_KEY", ""},
		{"OPENAI_API_KEY", "OPENAI"},
		{"MY_SCRIPT_KEY", "OPENAI"},
		{"ANTHROPIC_API_KEY", "ANTHROPIC"},
	}
	for _, typ := range credpolicyTypes {
		if !credpolicy.Known(typ) {
			t.Fatalf("%s is not a credpolicy type", typ)
		}
		for _, n := range namings {
			cred := Credential{ID: "c-" + typ, EnvVarName: n.env, Provider: n.provider, Type: typ, PlainValue: typedLLMValue}
			if !(SidecarHeldCredential(cred) && LLMShapedKey(cred)) {
				continue
			}
			if reachesAgent(t, cred) {
				t.Errorf("%s %s/%s is classified sidecar-held but reaches the agent", typ, n.env, n.provider)
			}
		}
	}
	for _, typ := range []string{"SECRET", "GENERIC_SECRET", "CLI_TOKEN", "USERPASS", "SSH_KEY", "CERTIFICATE"} {
		if SidecarHeldType(typ) {
			t.Errorf("%s is file-delivered and must not be sidecar-held", typ)
		}
	}
}

// The backstop sees a SEALED file-delivered LLM-shaped key and fails the run on
// both paths; a non-SEALED one is warned with the flag off and enforced on.
func TestLLMKeyBackstop_FileDeliveredTypesDecided(t *testing.T) {
	for _, typ := range []string{"SECRET", "GENERIC_SECRET", "CLI_TOKEN", "USERPASS"} {
		for _, viaSidecar := range []bool{true, false} {
			sealed := Credential{ID: "c-sealed", EnvVarName: "OPENAI_API_KEY", Provider: "OPENAI", Type: typ, PlainValue: typedLLMValue, Sensitivity: creddelivery.SensitivitySealed}
			req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: "CLAUDE_CODE", Credentials: []Credential{sealed}}
			err := credentialWriteRefusedError(credentialWriteRefusals(req, viaSidecar, false, nil), false)
			if err == nil || !strings.Contains(err.Error(), "c-sealed") || !strings.Contains(err.Error(), string(creddelivery.ConsumerAgentFile)) {
				t.Errorf("%s viaSidecar=%v: err = %v, want an agent_file refusal naming c-sealed", typ, viaSidecar, err)
			}

			plain := sealed
			plain.Sensitivity = ""
			req.Credentials = []Credential{plain}
			refusals := credentialWriteRefusals(req, viaSidecar, false, nil)
			if len(refusals) == 0 {
				t.Errorf("%s viaSidecar=%v flag off: no refusal, want warnings", typ, viaSidecar)
			}
			for _, r := range refusals {
				if r.Enforced {
					t.Errorf("%s viaSidecar=%v flag off: refusal %+v enforced, want a warning", typ, viaSidecar, r)
				}
			}
			req.credDeliveryV2 = true
			if err := credentialWriteRefusedError(credentialWriteRefusals(req, viaSidecar, false, nil), false); err == nil {
				t.Errorf("%s viaSidecar=%v flag on: want an enforced refusal", typ, viaSidecar)
			}
		}
	}
	// Keeper on withholds SECRET from every channel, so there is nothing to
	// decide.
	sec := Credential{ID: "c-sec", EnvVarName: "OPENAI_API_KEY", Provider: "OPENAI", Type: "SECRET", PlainValue: typedLLMValue, Sensitivity: creddelivery.SensitivitySealed}
	if r := credentialWriteRefusals(AgentRunRequest{CLIAdapter: "CLAUDE_CODE", Credentials: []Credential{sec}}, true, true, nil); len(r) != 0 {
		t.Errorf("Keeper on: refusals = %+v, want none", r)
	}
}
