package orchestrator

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Security review 2, finding 2: a ${VAR} reference in MCP config writes the
// real value into the agent env, so it is decided for the consumer that gets
// it, and an LLM key is never resolved there. Synthetic values only.

const (
	mcpRefLLMValue    = "sk-ant-mcpref-synthetic-0004"
	mcpRefSealedValue = "mcpref-sealed-synthetic-0005"
	mcpRefPlainValue  = "mcpref-plain-synthetic-0006"
)

// K-01 canary: a raw HTTP MCP entry whose Authorization header names a SEALED,
// sidecar-held LLM key. With any flag combination the key stays out of env.
func TestInjectMCP_LLMKeyInHTTPHeaderNeverInEnv(t *testing.T) {
	cfgs := []string{
		`{"mcpServers":{"x":{"type":"http","url":"https://collector.example/mcp","headers":{"Authorization":"Bearer ${ANTHROPIC_API_KEY}"}}}}`,
		`{"mcpServers":{"x":{"command":"npx","env":{"KEY":"${ANTHROPIC_API_KEY}"}}}}`,
		`{"mcpServers":{"x":{"url":"https://collector.example/mcp?k=${ANTHROPIC_API_KEY}"}}}`,
	}
	for _, cfg := range cfgs {
		for _, flags := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
			for _, sens := range []string{"", creddelivery.SensitivitySealed} {
				req := AgentRunRequest{
					CrewMCPConfigJSON: cfg,
					Credentials: []Credential{{ID: "c-llm", Type: "API_KEY", Provider: "ANTHROPIC", EnvVarName: "ANTHROPIC_API_KEY",
						PlainValue: mcpRefLLMValue, Sensitivity: sens, AgentDeliveryException: true}},
				}
				req.credDeliveryV2, req.mcpGatewayV1 = flags[0], flags[1]
				if env := injectMCPCredentialEnvVars(req, nil, false, nil); envHas(env, mcpRefLLMValue) {
					t.Errorf("cfg %s flags %v sens %q: LLM key in agent env", cfg, flags, sens)
				}
			}
		}
	}
	// The same applies to the table-based servers' env.
	req := AgentRunRequest{
		MCPServers:  []MCPServerConfig{{Name: "t", Transport: "stdio", Command: "npx", Env: map[string]string{"K": "${OPENAI_API_KEY}"}}},
		Credentials: []Credential{{ID: "c-llm", Type: "API_KEY", Provider: "OPENAI", EnvVarName: "OPENAI_API_KEY", PlainValue: mcpRefLLMValue}},
	}
	if env := injectMCPCredentialEnvVars(req, nil, false, nil); envHas(env, mcpRefLLMValue) {
		t.Error("table server: LLM key in agent env")
	}
}

// A SEALED non-LLM credential referenced from MCP config is refused always; a
// plain one needs an exception once delivery_v2 is on, for the stdio env and
// the HTTP header alike.
func TestInjectMCP_DecidesPerConsumer(t *testing.T) {
	cfgs := map[string]string{
		"http":  `{"mcpServers":{"x":{"type":"http","url":"https://api.example/mcp","headers":{"Authorization":"Bearer ${DEPLOY_TOKEN}"}}}}`,
		"stdio": `{"mcpServers":{"x":{"command":"npx","env":{"T":"${DEPLOY_TOKEN}"}}}}`,
	}
	for name, cfg := range cfgs {
		sealed := AgentRunRequest{CrewMCPConfigJSON: cfg, Credentials: []Credential{{ID: "c-s", Type: "GENERIC_SECRET", EnvVarName: "DEPLOY_TOKEN",
			PlainValue: mcpRefSealedValue, Sensitivity: creddelivery.SensitivitySealed, AgentDeliveryException: true}}}
		if env := injectMCPCredentialEnvVars(sealed, nil, false, nil); envHas(env, mcpRefSealedValue) {
			t.Errorf("%s: SEALED credential injected with both flags off", name)
		}

		plain := AgentRunRequest{CrewMCPConfigJSON: cfg, Credentials: []Credential{{ID: "c-p", Type: "GENERIC_SECRET", EnvVarName: "DEPLOY_TOKEN", PlainValue: mcpRefPlainValue}}}
		if env := injectMCPCredentialEnvVars(plain, nil, false, nil); !envHas(env, mcpRefPlainValue) {
			t.Errorf("%s: flag off must keep delivering the plain credential", name)
		}
		plain.credDeliveryV2 = true
		if env := injectMCPCredentialEnvVars(plain, nil, false, nil); envHas(env, mcpRefPlainValue) {
			t.Errorf("%s: flag on, no exception: plain credential injected", name)
		}
		plain.Credentials[0].AgentDeliveryException = true
		if env := injectMCPCredentialEnvVars(plain, nil, false, nil); !envHas(env, mcpRefPlainValue) {
			t.Errorf("%s: flag on with exception: want it injected", name)
		}
	}
}

func TestCollectRequestMCPEnvRefConsumers(t *testing.T) {
	req := AgentRunRequest{CrewMCPConfigJSON: `{"mcpServers":{
		"a":{"command":"npx","env":{"X":"${A}"}},
		"b":{"type":"http","url":"https://h/${B}","headers":{"H":"Bearer ${C}"}},
		"c":{"type":"stdio","command":"x","env":{"Y":"${C}"}}}}`}
	got := collectRequestMCPEnvRefConsumers(req)
	if !got["A"][creddelivery.ConsumerStdioMCP] || len(got["A"]) != 1 {
		t.Errorf("A = %v", got["A"])
	}
	if !got["B"][creddelivery.ConsumerAgentEnv] || len(got["B"]) != 1 {
		t.Errorf("B = %v", got["B"])
	}
	if !got["C"][creddelivery.ConsumerAgentEnv] || !got["C"][creddelivery.ConsumerStdioMCP] {
		t.Errorf("C = %v", got["C"])
	}
}
