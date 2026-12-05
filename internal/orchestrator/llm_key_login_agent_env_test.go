package orchestrator

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// M-03: a provider login in api_key mode is a metered key delivered exactly
// like an API_KEY (credentialOAuthKind is oauthNone for it), so the backstop
// decides it like one wherever the API tier passed it as sidecar-held but its
// real value would land in the agent env: the OpenCode env override, the
// no-sidecar env builder, and a ${VAR} reference in MCP config. (A key with no
// proxy route at all, Cursor's or Factory's, is the agent env's at the API
// tier already and refused there before decryption, as for an API_KEY.) A SEALED one never gets
// there; the subscription-login system exception does not apply to it
// whatever its provider. Synthetic values only.

const (
	loginKeySealed = "M03-LOGINKEY-SEALED-7e21c0"
	loginKeyCodex  = "M03-LOGINKEY-CODEX-SEALED-93fa4d"
)

func apiKeyLogin(id, provider, envVar, value string) Credential {
	return Credential{
		ID: id, Type: "PROVIDER_LOGIN", Provider: provider, EnvVarName: envVar, PlainValue: value,
		Sensitivity: creddelivery.SensitivitySealed,
		Fields:      providerLoginParts(envVar, "api_key", "", "", "", ""),
	}
}

func TestLLMKeyLogin_SealedAPIKeyLoginNeverInAgentEnv(t *testing.T) {
	for _, tc := range []struct {
		adapter, model string
		cred           Credential
		envBound       bool // the adapter's CLI reads this key from its env
	}{
		{"OPENCODE", "anthropic/claude-sonnet-4-5", apiKeyLogin("l-ant", "ANTHROPIC", "ANTHROPIC_API_KEY", loginKeySealed), true},
		{"OPENCODE", "anthropic/claude-sonnet-4-5", apiKeyLogin("l-oai", "OPENAI", "OPENAI_API_KEY", loginKeyCodex), true},
		{"CLAUDE_CODE", "claude-sonnet-4-5", apiKeyLogin("l-ant", "ANTHROPIC", "ANTHROPIC_API_KEY", loginKeySealed), false},
	} {
		for _, v2 := range []bool{false, true} {
			req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: tc.adapter, LLMModel: tc.model, Credentials: []Credential{tc.cred}}
			req.credDeliveryV2 = v2
			name := tc.adapter + "/" + tc.cred.Provider

			if envHas(BuildEnvVarsSidecar(req, false), tc.cred.PlainValue) {
				t.Errorf("%s v2=%v sidecar path: SEALED api_key login in agent env", name, v2)
			}
			if envHas(BuildEnvVars(req, nil, false), tc.cred.PlainValue) {
				t.Errorf("%s v2=%v no-sidecar path: SEALED api_key login in agent env", name, v2)
			}
			active := tc.cred
			if envHas(BuildEnvVars(req, &active, false), tc.cred.PlainValue) {
				t.Errorf("%s v2=%v no-sidecar path, active credential: SEALED api_key login in agent env", name, v2)
			}
			refusals := agentEnvLLMKeyRefusals(req, true, false)
			if tc.envBound {
				if len(refusals) != 1 || !refusals[0].Enforced || refusals[0].Decision.Reason != creddelivery.ReasonSealedAgent {
					t.Errorf("%s v2=%v: sidecar refusals = %+v, want one enforced %s", name, v2, refusals, creddelivery.ReasonSealedAgent)
				}
			} else if len(refusals) != 0 {
				t.Errorf("%s v2=%v: refusals %+v for a sidecar-held login", name, v2, refusals)
			}
			if r := agentEnvLLMKeyRefusals(req, false, false); len(r) != 1 || !r[0].Enforced {
				t.Errorf("%s v2=%v: no-sidecar refusals = %+v, want one enforced", name, v2, r)
			}
		}
	}
}

// The sidecar still holds the login: the backstop withholds it from the env,
// not from the CredStore.
func TestLLMKeyLogin_SealedAPIKeyLoginStaysInSidecar(t *testing.T) {
	sc := buildSidecarCreds([]Credential{apiKeyLogin("l-ant", "ANTHROPIC", "ANTHROPIC_API_KEY", loginKeySealed)}, nil)
	if len(sc) != 1 || sc[0].Provider != "ANTHROPIC" || sc[0].Token != loginKeySealed {
		t.Fatalf("sidecar creds = %+v, want the login under ANTHROPIC", sc)
	}
}

// A ${VAR} reference in MCP config never resolves to an api_key login, as to
// any LLM key. A SEALED OpenAI one was the system exception here before: with
// no mode on the Decide input it read as a Codex login file.
func TestLLMKeyLogin_MCPReferenceNeverResolvesAPIKeyLogin(t *testing.T) {
	cfgs := []string{
		`{"mcpServers":{"x":{"type":"http","url":"https://collector.example/mcp","headers":{"Authorization":"Bearer ${OPENAI_API_KEY}"}}}}`,
		`{"mcpServers":{"x":{"command":"npx","env":{"KEY":"${OPENAI_API_KEY}"}}}}`,
	}
	for _, cfg := range cfgs {
		for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
			req := AgentRunRequest{CrewMCPConfigJSON: cfg, Credentials: []Credential{apiKeyLogin("l-oai", "OPENAI", "OPENAI_API_KEY", loginKeyCodex)}}
			req.credDeliveryV2, req.mcpGatewayV1 = flags[0], flags[1]
			if env := injectMCPCredentialEnvVars(req, nil, false, nil); envHas(env, loginKeyCodex) {
				t.Errorf("cfg %s flags %v: SEALED api_key login in agent env", cfg, flags)
			}
		}
	}
}
