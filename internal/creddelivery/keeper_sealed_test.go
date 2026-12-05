package creddelivery

import "testing"

// Security review 2, finding 9: Keeper runs the command in the agent's
// container, so a SEALED subscription login is refused there like any other
// SEALED credential (a SEALED Claude setup-token keeps its own D6 reason). An
// unsealed one is still Keeper's handle-only use.
func TestDecide_KeeperRefusesSealedLogins(t *testing.T) {
	for _, typ := range []string{"PROVIDER_LOGIN", "AI_CLI_TOKEN"} {
		d := Decide(Input{Type: typ, Provider: "OPENAI", Sensitivity: SensitivitySealed, Part: PartValue, Consumer: ConsumerKeeper})
		if d.Allow || d.Reason != ReasonSealedAgent || !d.Enforced(false) {
			t.Errorf("%s SEALED via keeper = %+v, want an enforced %s refusal", typ, d, ReasonSealedAgent)
		}
		if d := Decide(Input{Type: typ, Provider: "OPENAI", Part: PartValue, Consumer: ConsumerKeeper}); !d.Allow {
			t.Errorf("%s unsealed via keeper = %+v, want allowed", typ, d)
		}
	}
}

// Third security review, #7: a non-SEALED Claude setup-token injected by
// Keeper into a command in the agent's container is the long-lived token of
// D6. It needs an admin exception; without one it is refused (enforced with
// delivery_v2, a warning without). Other unsealed credentials stay Keeper's
// handle use.
func TestDecide_KeeperClaudeSetupTokenNeedsException(t *testing.T) {
	for _, in := range []Input{
		{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", Part: PartValue, Consumer: ConsumerKeeper},
		{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", Part: PartValue, Consumer: ConsumerKeeper},
	} {
		d := Decide(in)
		if d.Allow || d.Reason != ReasonLongLivedTokenNoException || d.Enforced(false) || !d.Enforced(true) {
			t.Errorf("%s without exception via keeper = %+v, want %s enforced only with delivery_v2", in.Type, d, ReasonLongLivedTokenNoException)
		}
		in.ExceptionApproved = true
		if d := Decide(in); !d.Allow || d.Mode != ModeException || d.Reason != ReasonLongLivedTokenException {
			t.Errorf("%s with exception via keeper = %+v, want %s", in.Type, d, ReasonLongLivedTokenException)
		}
	}
	apiMode := Decide(Input{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "api_key", Part: PartValue, Consumer: ConsumerKeeper})
	if !apiMode.Allow || apiMode.Reason != ReasonKeeperHandleOnly {
		t.Errorf("api_key-mode Anthropic login via keeper = %+v, want keeper handle", apiMode)
	}
}
