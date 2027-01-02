package orchestrator

// M-03 end to end, orchestrator half. testdata/m03_resolve_credentials.json
// is what the API's resolve endpoint returns for two runs
// (internal/api/credential_delivery_m03_login_test.go pins that response to
// this file); here each one runs through RunAgent on the K-01 fake runtime
// and everything the agent side can read is scanned (exec argv/env/stdin,
// CopyToContainer, logs, journal, audit, events, run state):
//
//   - Claude Code with a SEALED Anthropic api_key login: the key lives only in
//     the sidecar boot payload. Its id_token part is refused by the API and
//     absent from the response; fed to the orchestrator anyway (a stale or
//     bypassed API answer), it is still written nowhere.
//   - Codex with a SEALED subscription login: the id_token is the system
//     exception and reaches $CODEX_HOME/auth.json next to the placeholder
//     refresh token; the real refresh token, fed in anyway, reaches nothing.
//
// Both with credentials.delivery_v2 on and off. Synthetic values only.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/codexauth"
)

const (
	m03AnthropicKey     = "M03CANARY-ANTHROPIC-KEY-4c1e9a7b20" //gitleaks:allow synthetic M-03 canary, not a key
	m03AnthropicIDToken = "M03CANARY-ANTHROPIC-IDTOKEN-8f3a6d1c55"
	m03CodexIDToken     = "M03CANARY-CODEX-IDTOKEN-2b7e0c9f14"
	m03CodexRefresh     = "M03CANARY-CODEX-REFRESH-6d5a3e8b91"
)

// m03Resolved returns the resolve response credentials of one scenario.
func m03Resolved(t *testing.T, scenario string) []Credential {
	t.Helper()
	raw, err := os.ReadFile("testdata/m03_resolve_credentials.json")
	if err != nil {
		t.Fatal(err)
	}
	var all map[string][]Credential
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	creds, ok := all[scenario]
	if !ok || len(creds) == 0 {
		t.Fatalf("fixture has no scenario %q", scenario)
	}
	return creds
}

// m03Request is a run of adapter with the scenario's credentials, extra parts
// appended to the login (the hostile variants), and the K-01 exception
// credential as the scanner's positive control.
func m03Request(t *testing.T, adapter, provider, model, scenario string, extra ...CredentialField) AgentRunRequest {
	t.Helper()
	req := covRunReq()
	req.CLIAdapter, req.LLMProvider, req.LLMModel = adapter, provider, model
	creds := m03Resolved(t, scenario)
	creds[0].Fields = append(creds[0].Fields, extra...)
	req.Credentials = append(creds, k01ExceptionCredential())
	return req
}

func TestM03_SealedAnthropicAPIKeyLogin_EndToEnd(t *testing.T) {
	const scenario = "claude_code_sealed_anthropic_api_key_login"
	for _, v2 := range []bool{false, true} {
		for _, hostile := range []bool{false, true} {
			name := map[bool]string{false: "v2=off", true: "v2=on"}[v2] + map[bool]string{false: "/as resolved", true: "/id_token fed in anyway"}[hostile]
			t.Run(name, func(t *testing.T) {
				var extra []CredentialField
				if hostile {
					extra = append(extra, CredentialField{Key: "id_token", EnvVar: "ANTHROPIC_API_KEY_ID_TOKEN", Value: m03AnthropicIDToken, IsSecret: true})
				} else {
					for _, f := range m03Resolved(t, scenario)[0].Fields {
						if f.IsSecret || strings.Contains(f.Value, m03AnthropicIDToken) {
							t.Fatalf("resolve response carries a secret part of the SEALED Anthropic login: %s", f.Key)
						}
					}
				}
				r := k01Execute(t, m03Request(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-5", scenario, extra...), true, v2)
				key := k01Item{"SEALED Anthropic api_key login (sidecar)", m03AnthropicKey}
				id := k01Item{"SEALED Anthropic login id_token", m03AnthropicIDToken}
				k01Assert(t, r, []k01Item{key, id}, []k01Item{key}, false)
				_, sidecar := r.agentSide()
				if hits := k01Find(sidecar, m03AnthropicIDToken); len(hits) > 0 {
					t.Errorf("id_token in the sidecar boot payload: %v", hits)
				}
			})
		}
	}
}

func TestM03_SealedCodexLogin_IDTokenReachesAuthFileOnly(t *testing.T) {
	const scenario = "codex_sealed_subscription_login"
	for _, v2 := range []bool{false, true} {
		for _, hostile := range []bool{false, true} {
			name := map[bool]string{false: "v2=off", true: "v2=on"}[v2] + map[bool]string{false: "/as resolved", true: "/refresh token fed in anyway"}[hostile]
			t.Run(name, func(t *testing.T) {
				var extra []CredentialField
				if hostile {
					extra = append(extra, CredentialField{Key: "refresh_token", EnvVar: "OPENAI_API_KEY_REFRESH_TOKEN", Value: m03CodexRefresh, IsSecret: true})
				} else if strings.Contains(strings.Join(fieldValues(m03Resolved(t, scenario)[0]), "\n"), m03CodexRefresh) {
					t.Fatal("resolve response carries the Codex refresh token")
				}
				r := k01Execute(t, m03Request(t, "CODEX_CLI", "OPENAI", "gpt-5.5", scenario, extra...), true, v2)
				k01Assert(t, r, []k01Item{{"Codex refresh token", m03CodexRefresh}}, nil, false)

				agent, sidecar := r.agentSide()
				if hits := k01Find(sidecar, m03CodexRefresh); len(hits) > 0 {
					t.Errorf("refresh token in the sidecar boot payload: %v", hits)
				}
				// The system exception: the id_token is in the rendered
				// auth.json, next to the placeholder refresh token, and in no
				// env block.
				inFile := false
				for _, h := range agent {
					text := gwExpand(h.text)
					if strings.Contains(text, m03CodexIDToken) && strings.Contains(text, codexauth.PlaceholderRefreshToken) &&
						strings.Contains(text, `"id_token"`) {
						inFile = true
					}
					if strings.HasSuffix(h.where, ".env") && strings.Contains(text, m03CodexIDToken) {
						t.Errorf("Codex id_token in an env block: %s", h.where)
					}
				}
				if !inFile {
					t.Error("Codex id_token did not reach auth.json with the placeholder refresh token")
				}
			})
		}
	}
}

func fieldValues(c Credential) []string {
	out := make([]string, 0, len(c.Fields))
	for _, f := range c.Fields {
		out = append(out, f.Value)
	}
	return out
}
