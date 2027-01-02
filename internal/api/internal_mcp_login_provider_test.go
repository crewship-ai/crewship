package api

import (
	"context"
	"testing"
)

// M-03: a ${VAR} reference that resolves to a subscription login carries the
// login's provider. Without it the orchestrator cannot tell a Codex auth.json
// or Gemini oauth_creds.json (whose value holds the real refresh token) from a
// Claude setup-token, and classifies every provider-less AI_CLI_TOKEN as the
// Claude login it exports into CLAUDE_CODE_OAUTH_TOKEN; with the provider it
// keeps a JSON login out of the env (injectMCPCredentialEnvVars).
func TestAutoResolveMCP_SubscriptionLoginCarriesProvider(t *testing.T) {
	for _, provider := range []string{"OPENAI", "GOOGLE"} {
		t.Run(provider, func(t *testing.T) {
			h, wsID, agentID := mcpScopeRig(t)
			covSeedMCPCred(t, h.db, wsID, "test-user-id", "cred-login", "codex-login-m03", "AI_CLI_TOKEN",
				covEnc(t, `{"tokens":{"refresh_token":"rt.REAL-SECRET"}}`), nil)
			execOrFatal(t, h.db, `UPDATE credentials SET provider = ? WHERE id = 'cred-login'`, provider)
			execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('ac-login', ?, 'cred-login', 'LOGIN_SLOT', 1)`, agentID)
			out := h.autoResolveMCPCredentialsGated(context.Background(), agentID, wsID, nil, h.newRunDeliveryGate(agentID),
				`{"mcpServers":{"s":{"env":{"T":"${CODEX_LOGIN_M03}"}}}}`)
			for _, e := range out {
				if e.EnvVar == "CODEX_LOGIN_M03" {
					if e.Provider != provider {
						t.Fatalf("resolved login entry provider = %q, want %q (entry %+v)", e.Provider, provider, e)
					}
					return
				}
			}
			t.Fatalf("login not resolved through ${CODEX_LOGIN_M03}: %+v", out)
		})
	}
}
