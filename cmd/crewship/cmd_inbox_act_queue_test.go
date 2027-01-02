package main

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestInboxAnswerSaysWhatItWaitsFor(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		paused      bool
		want, not   string
	}{
		{"delivered", "dispatched", false, "delivered to the agent's session", "administrator"},
		{"the queue is on hold", "dispatched", true, "waits for an administrator to resume the queue", "ends"},
		{"behind a run", "queued", false, "waits until run asg_1 ends", "delivered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := covStubCli9(t)
			answer := map[string]any{"id": "card", "state": "resolved", "action": "answer",
				"receipt": map[string]any{"run_id": "asg_1", "dispatch_state": tc.state, "seq": 4}}
			if tc.paused {
				answer["queue_paused"] = true
			}
			s.OnPost("/api/v1/inbox/card/act", clitest.JSONResponse(200, answer))
			if err := inboxActCmd.Flags().Set("input", "yes"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = inboxActCmd.Flags().Set("input", "") })
			var err error
			out := covCaptureAll(t, func() { err = inboxActCmd.RunE(inboxActCmd, []string{"card", "answer"}) })
			if err != nil || !strings.Contains(out, tc.want) || strings.Contains(out, tc.not) {
				t.Fatalf("err %v, output %q", err, out)
			}
		})
	}
}
