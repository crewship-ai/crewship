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
		{"sealed codex provider login system exception", Input{Type: "PROVIDER_LOGIN", Provider: "OPENAI", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, true, ModeException, ReasonProviderLogin},
		{"unsealed codex provider login to agent file system exception", Input{Type: "PROVIDER_LOGIN", Provider: "OPENAI", Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
		// Claude setup-token (owner decision D6): a long-lived token, never a
		// system exception.
		{"sealed claude cli token refused", Input{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv, ExceptionApproved: true}, false, ModeRefused, ReasonSealedLongLivedToken},
		{"sealed claude cli token without provider refused", Input{Type: "AI_CLI_TOKEN", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonSealedLongLivedToken},
		{"sealed claude provider login refused to file", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, false, ModeRefused, ReasonSealedLongLivedToken},
		{"sealed claude provider login empty mode refused", Input{Type: "PROVIDER_LOGIN", Provider: "anthropic", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonSealedLongLivedToken},
		{"sealed claude provider login subscription refused", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "subscription", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonSealedLongLivedToken},
		{"claude cli token without exception refused", Input{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonLongLivedTokenNoException},
		{"claude provider login without exception refused", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", Consumer: ConsumerAgentFile}, false, ModeRefused, ReasonLongLivedTokenNoException},
		{"claude cli token with exception", Input{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Consumer: ConsumerAgentEnv, ExceptionApproved: true}, true, ModeException, ReasonLongLivedTokenException},
		{"claude provider login with exception", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", Part: PartValue, Consumer: ConsumerAgentFile, ExceptionApproved: true}, true, ModeException, ReasonLongLivedTokenException},
		{"sealed claude token not through keeper", Input{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Sensitivity: SensitivitySealed, Consumer: ConsumerKeeper}, false, ModeRefused, ReasonSealedLongLivedToken},
		{"sealed claude token to sidecar still protected", Input{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Sensitivity: SensitivitySealed, Consumer: ConsumerSidecarProxy}, true, ModeProtected, ReasonSidecar},
		// Everything else keeps its behaviour: the Anthropic metered key stored
		// as a provider login, and the Codex and Gemini logins.
		{"sealed anthropic api_key provider login not to an agent file (M-03)", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "api_key", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, false, ModeRefused, ReasonSealedAgent},
		{"anthropic api_key provider login through the sidecar", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "api_key", Sensitivity: SensitivitySealed, Consumer: ConsumerSidecarProxy}, true, ModeProtected, ReasonSidecar},
		{"sealed codex cli token system exception", Input{Type: "AI_CLI_TOKEN", Provider: "OPENAI", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
		{"codex cli token system exception", Input{Type: "AI_CLI_TOKEN", Provider: "OPENAI", Consumer: ConsumerAgentEnv}, true, ModeException, ReasonProviderLogin},
		{"sealed gemini cli token system exception", Input{Type: "AI_CLI_TOKEN", Provider: "GOOGLE", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
		{"sealed gemini provider login system exception", Input{Type: "PROVIDER_LOGIN", Provider: "GOOGLE", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
		{"gemini provider login system exception", Input{Type: "PROVIDER_LOGIN", Provider: "GOOGLE", Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
		{"sealed codex login not through keeper", Input{Type: "PROVIDER_LOGIN", Provider: "OPENAI", Sensitivity: SensitivitySealed, Consumer: ConsumerKeeper}, false, ModeRefused, ReasonSealedAgent},
		{"sealed claude provider login field refused (M-03: exception is Codex/Gemini only)", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", Part: PartField, Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, false, ModeRefused, ReasonSealedAgent},
		{"claude provider login field needs an exception", Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", Part: PartField, Consumer: ConsumerAgentFile}, false, ModeRefused, ReasonNoProtectedPath},
		{"sealed api_key-mode login to env refused", Input{Type: "PROVIDER_LOGIN", Provider: "OPENCODE_GO", LoginMode: "api_key", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentEnv}, false, ModeRefused, ReasonSealedAgent},
		{"sealed codex login field to file is the system exception", Input{Type: "PROVIDER_LOGIN", Provider: "OPENAI", Part: PartField, Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
		{"sealed gemini cli token to file is the system exception", Input{Type: "AI_CLI_TOKEN", Provider: "GOOGLE", Sensitivity: SensitivitySealed, Consumer: ConsumerAgentFile}, true, ModeException, ReasonProviderLogin},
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
		{ReasonSealedLongLivedToken, false, true, true},
		{ReasonLongLivedTokenNoException, false, false, true},
		{ReasonLongLivedTokenException, true, false, false},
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

// TestReasonMessageNamesTheClaudeToken: the run-failure text for a sealed
// Claude setup-token says why, and the exception reason uses the D6 label.
func TestReasonMessageNamesTheClaudeToken(t *testing.T) {
	if got := ReasonMessage(ReasonSealedLongLivedToken); got != "a sealed long-lived Claude token cannot be given to the agent process" {
		t.Errorf("ReasonMessage(sealed) = %q", got)
	}
	if got := ReasonMessage(ReasonLongLivedTokenNoException); got == "" || got[:len(LongLivedTokenLabel)] != LongLivedTokenLabel {
		t.Errorf("ReasonMessage(no exception) = %q, want it to start with %q", got, LongLivedTokenLabel)
	}
	if ReasonMessage(ReasonSealedAgent) != "" {
		t.Errorf("ReasonMessage of an unrelated reason must be empty")
	}
}

// Security review 3, finding 2: a sidecar-held type holding a Claude
// setup-token (by value shape) is decided by D6 like the login types.
func TestDecide_ValueShapedSetupTokenIsD6(t *testing.T) {
	if ValueShapeOf("sk-ant-oat01-SYNTH") != ValueShapeClaudeSetupToken || ValueShapeOf("sk-ant-api03-SYNTH") != "" {
		t.Fatal("ValueShapeOf misclassifies")
	}
	in := Input{CredentialID: "c", Type: "API_KEY", Provider: "ANTHROPIC", Part: PartValue, Consumer: ConsumerAgentEnv, Purpose: "agent_run", ValueShape: ValueShapeClaudeSetupToken}
	d := Decide(in)
	if d.Allow || d.Reason != ReasonLongLivedTokenNoException {
		t.Fatalf("shaped API_KEY without exception: %+v", d)
	}
	in.Sensitivity = SensitivitySealed
	in.ExceptionApproved = true
	if d := Decide(in); d.Allow || !d.Enforced(false) {
		t.Fatalf("SEALED shaped API_KEY: %+v, want an always-enforced refusal", d)
	}
	in.Sensitivity = ""
	if d := Decide(in); !d.Allow {
		t.Fatalf("excepted shaped API_KEY refused: %+v", d)
	}
}

// ReasonLoginFileOnly is enforced with the flag off.
func TestEnforced_LoginFileOnlyAlways(t *testing.T) {
	if !(Decision{Allow: false, Mode: ModeRefused, Reason: ReasonLoginFileOnly}).Enforced(false) {
		t.Fatal("login_file_only not enforced with delivery_v2 off")
	}
}

// Security review 4, finding 5: Keeper decides a Claude setup-token by shape
// for every type a value can be stored as (the API passes the shape of the
// opened value), not only for the typed logins: refused without an exception,
// never when SEALED.
func TestDecide_KeeperSetupTokenByShapeForEveryType(t *testing.T) {
	for _, typ := range []string{"SECRET", "GENERIC_SECRET", "API_KEY", "CLI_TOKEN"} {
		in := Input{CredentialID: "c", Type: typ, Provider: "ANTHROPIC", Part: PartValue, Consumer: ConsumerKeeper, ValueShape: ValueShapeClaudeSetupToken}
		if d := Decide(in); d.Allow || d.Reason != ReasonLongLivedTokenNoException {
			t.Errorf("%s without exception: %+v, want refused %s", typ, d, ReasonLongLivedTokenNoException)
		}
		in.ExceptionApproved = true
		if d := Decide(in); !d.Allow || d.Reason != ReasonLongLivedTokenException {
			t.Errorf("%s with exception: %+v, want %s", typ, d, ReasonLongLivedTokenException)
		}
		in.Sensitivity = SensitivitySealed
		if d := Decide(in); d.Allow || !d.Enforced(false) {
			t.Errorf("%s SEALED: %+v, want an enforced refusal", typ, d)
		}
	}
}
