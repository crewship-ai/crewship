package creddelivery

import "testing"

func TestDecide(t *testing.T) {
	cases := []struct {
		name   string
		in     Input
		allow  bool
		mode   Mode
		reason string
	}{
		{"sidecar proxy always", Input{Sensitivity: SensitivitySealed, Consumer: ConsumerSidecarProxy}, true, ModeProtected, ReasonSidecar},
		{"gateway always", Input{HandleOnly: true, Consumer: ConsumerMCPGateway}, true, ModeProtected, ReasonSidecar},
		{"server always", Input{Sensitivity: SensitivitySealed, HandleOnly: true, Consumer: ConsumerServer}, true, ModeProtected, ReasonServerSide},
		{"sealed never to human", Input{Sensitivity: SensitivitySealed, Consumer: ConsumerHumanReveal}, false, ModeRefused, ReasonSealedNoHuman},
		{"sealed api key not to agent env", Input{Type: "API_KEY", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv, ExceptionApproved: true}, false, ModeRefused, ReasonSealedAgent},
		{"sealed provider login system exception", Input{Type: "PROVIDER_LOGIN", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, true, ModeException, ReasonProviderLogin},
		{"unsealed claude subscription token system exception", Input{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Consumer: ConsumerAgentEnv}, true, ModeException, ReasonProviderLogin},
		{"sealed claude subscription token system exception", Input{Type: "AI_CLI_TOKEN", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, true, ModeException, ReasonProviderLogin},
		{"unsealed provider login to agent file system exception", Input{Type: "PROVIDER_LOGIN", Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
		{"handle_only provider login still refused", Input{Type: "PROVIDER_LOGIN", HandleOnly: true, Consumer: ConsumerAgentFile}, false, ModeRefused, ReasonHandleOnly},
		{"handle_only cli token still refused", Input{Type: "AI_CLI_TOKEN", Sensitivity: SensitivitySealed, HandleOnly: true, Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonHandleOnly},
		{"sealed login not to stdio mcp", Input{Type: "PROVIDER_LOGIN", Sensitivity: SensitivitySealed, Consumer: ConsumerStdioMCP}, false, ModeRefused, ReasonSealedAgent},
		{"unsealed cli token not to stdio mcp without exception", Input{Type: "AI_CLI_TOKEN", Consumer: ConsumerStdioMCP}, false, ModeRefused, ReasonNoProtectedPath},
		{"sealed generic secret still refused", Input{Type: "GENERIC_SECRET", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, false, ModeRefused, ReasonSealedAgent},
		{"cli token refresh part refused", Input{Type: "AI_CLI_TOKEN", Part: PartRefreshToken, Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonRefreshMaterial},
		{"handle_only not to agent file", Input{HandleOnly: true, Consumer: ConsumerAgentFile, ExceptionApproved: true}, false, ModeRefused, ReasonHandleOnly},
		{"handle_only through keeper", Input{HandleOnly: true, Consumer: ConsumerKeeper}, true, ModeException, ReasonKeeperHandleOnly},
		{"sealed secret not through keeper", Input{Type: "SECRET", Sensitivity: SensitivitySealed, Consumer: ConsumerKeeper}, false, ModeRefused, ReasonSealedAgent},
		{"plain secret without exception refused", Input{Type: "SECRET", Consumer: ConsumerStdioMCP}, false, ModeRefused, ReasonNoProtectedPath},
		{"plain secret with admin exception", Input{Type: "SECRET", Consumer: ConsumerAgentEnv, ExceptionApproved: true}, true, ModeException, ReasonAdminException},
		{"unknown consumer refused", Input{Consumer: "x"}, false, ModeRefused, ReasonUnknownConsumer},
		// Refresh material (R2 of the matrix).
		{"login refresh token never to agent", Input{Type: "PROVIDER_LOGIN", Sensitivity: SensitivitySealed, Part: PartRefreshToken, Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonSealedAgent},
		{"oauth refresh material not to agent even with exception", Input{Type: "OAUTH2", Part: PartRefreshToken, Consumer: ConsumerAgentEnv, ExceptionApproved: true}, false, ModeRefused, ReasonRefreshMaterial},
		{"refresh material not to sidecar llm proxy", Input{Type: "API_KEY", Part: PartRefreshToken, Consumer: ConsumerSidecarProxy}, false, ModeRefused, ReasonRefreshMaterial},
		{"refresh material to oauth refresh", Input{Type: "OAUTH2", Sensitivity: SensitivitySealed, Part: PartRefreshToken, Consumer: ConsumerOAuthRefresh}, true, ModeProtected, ReasonServerSide},
		{"refresh material to gateway", Input{Type: "OAUTH2", Part: PartRefreshToken, Consumer: ConsumerMCPGateway}, true, ModeProtected, ReasonSidecar},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(tc.in)
			if d.Allow != tc.allow || d.Mode != tc.mode || d.Reason != tc.reason {
				t.Fatalf("Decide(%+v) = %+v, want allow=%v mode=%s reason=%s", tc.in, d, tc.allow, tc.mode, tc.reason)
			}
		})
	}
}

// TestDecisionEnforced pins the rollout contract: SEALED and handle_only
// refusals are enforced with the delivery-v2 flag off; every other refusal is
// enforced only with the flag on; an allowed decision is never enforced.
func TestDecisionEnforced(t *testing.T) {
	cases := []struct {
		reason  string
		allow   bool
		off, on bool
	}{
		{ReasonSealedAgent, false, true, true},
		{ReasonSealedNoHuman, false, true, true},
		{ReasonHandleOnly, false, true, true},
		{ReasonNoProtectedPath, false, false, true},
		{ReasonRefreshMaterial, false, false, true},
		{ReasonUnknownConsumer, false, false, true},
		{ReasonAdminException, true, false, false},
		{ReasonSidecar, true, false, false},
	}
	for _, tc := range cases {
		d := Decision{Allow: tc.allow, Reason: tc.reason}
		if got := d.Enforced(false); got != tc.off {
			t.Errorf("%s: Enforced(false) = %v, want %v", tc.reason, got, tc.off)
		}
		if got := d.Enforced(true); got != tc.on {
			t.Errorf("%s: Enforced(true) = %v, want %v", tc.reason, got, tc.on)
		}
	}
}
