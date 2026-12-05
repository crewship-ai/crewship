package creddelivery

import "testing"

// Security review 2, finding 9: Keeper runs the command in the agent's
// container, so a SEALED subscription login is refused there like any other
// SEALED credential. An unsealed one is still Keeper's handle-only use.
func TestDecide_KeeperRefusesSealedLogins(t *testing.T) {
	for _, typ := range []string{"PROVIDER_LOGIN", "AI_CLI_TOKEN"} {
		d := Decide(Input{Type: typ, Provider: "ANTHROPIC", Sensitivity: SensitivitySealed, Part: PartValue, Consumer: ConsumerKeeper})
		if d.Allow || d.Reason != ReasonSealedAgent || !d.Enforced(false) {
			t.Errorf("%s SEALED via keeper = %+v, want an enforced %s refusal", typ, d, ReasonSealedAgent)
		}
		if d := Decide(Input{Type: typ, Provider: "ANTHROPIC", Part: PartValue, Consumer: ConsumerKeeper}); !d.Allow {
			t.Errorf("%s unsealed via keeper = %+v, want allowed", typ, d)
		}
	}
}
