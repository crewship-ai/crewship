package work

import (
	"strings"
	"testing"
)

func TestSafeReasonKeepsTheLedgersOwnSentences(t *testing.T) {
	for _, own := range []string{
		"", "accepted", "claimed", "completed", HostChatInterruptedReason, HostChatLostReason,
		"cancel requested by user-1", "cancel requested: cancel requested by user-1",
		"cancelled while held: cancel requested by user-1",
		"cancel requested and the runtime at agent-run:r1 did not stop within the grace period",
		"cancel requested and the runtime is still alive at restricted-workflow:r1",
		"server shutdown: runtime stop could not be confirmed at agent-run:r1",
		`lease expired in runtime phase "starting"; a runtime may exist at "agent-run:r1" and must be checked`,
		"refused at dispatch: agent a1 was deleted while this work waited",
		"refused at dispatch: schedule was disabled while work waited",
		"deferred: deferred at dispatch: agent a1 is PENDING_REVIEW: it is held until an operator approves it",
		"the outcome waiting could not be recorded; it was: completed",
		"the run failed before the agent started: the crew did not start (no attempts left after 5)",
		ReasonNotShown,
	} {
		if got := SafeReason(own); got != own {
			t.Errorf("SafeReason(%q) = %q", own, got)
		}
	}
}

func TestSafeReasonNeverRepeatsAnErrorsText(t *testing.T) {
	const raw = "postCreateCommand \"setup --key MARK-COMMAND\" exited with code 1: MARK-OUTPUT\nMARK-LINE"
	for head, want := range map[string]string{
		"": ReasonNotShown,
		"webhook run failed before the agent started: crew runtime did not start: ": "the run failed before the agent started: the crew did not start",
		"webhook run failed before the agent started: start scheduled crew: ":       "the run failed before the agent started: the crew did not start",
		"webhook run failed before the agent started: ":                             "the run failed before the agent started",
		"webhook run input is unreadable: ":                                         "the run's input could not be read",
		"the runtime's outcome is unclear: ":                                        "the runtime's outcome is unclear",
		"authorization could not be checked at dispatch: ":                          "authorization could not be checked at dispatch",
		"refused at dispatch: ":                                                     "refused at dispatch",
		"deferred: deferred at dispatch: ":                                          "deferred: deferred at dispatch",
		"cancel requested: ":                                                        "cancel requested: " + ReasonNotShown,
		"the outcome failed could not be recorded (MARK); it was: ":                 "the outcome failed could not be recorded; it was: " + ReasonNotShown,
		"resolved by u1: runtime confirmed stopped by operator; ":                   "resolved by u1: runtime confirmed stopped by operator; outcome recorded",
	} {
		for _, tail := range []string{"", " (no attempts left after 5)"} {
			got := SafeReason(head + raw + tail)
			if got != want+tail || strings.Contains(got, "MARK") {
				t.Errorf("SafeReason(%q + error + %q) = %q", head, tail, got)
			}
			if again := SafeReason(got); again != got {
				t.Errorf("not stable: %q became %q", got, again)
			}
		}
	}
	// A sentence of the ledger with text behind it is not that sentence.
	for _, s := range []string{"accepted MARK", "completed\nMARK", "cancel requested by u1 MARK", "refused at dispatch: agent MARK a1 no longer exists"} {
		if got := SafeReason(s); strings.Contains(got, "MARK") {
			t.Errorf("SafeReason(%q) = %q", s, got)
		}
	}
}

// Only the gate's own sentence says that nothing was created. The same words
// inside another error prove nothing.
func TestSafeReasonIsNotSureFromWordsInsideAnError(t *testing.T) {
	const gate = "agent exec refused at the creation gate; no process was created"
	if got := SafeReason(gate); got != ReasonNotCreated {
		t.Errorf("the gate's sentence became %q", got)
	}
	for _, raw := range []string{gate + ": MARK", "MARK: " + gate} {
		if got := SafeReason(raw); got != ReasonNotShown {
			t.Errorf("SafeReason(%q) = %q", raw, got)
		}
	}
}
