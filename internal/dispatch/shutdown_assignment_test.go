package dispatch

import (
	"context"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/work"
)

// A server shutdown that ends an assignment leaves it as interrupted, so that
// nothing repeats it. Other work, a failure of its own and a stop that a person
// asked for keep what they say.
func TestShutdown_EndedAssignmentIsInterrupted(t *testing.T) {
	// An engine that obeys the signal leaves the context of the run alone: the
	// agent just exits, and only the dispatcher knows why.
	const own = "agent exited with code 143"
	for _, tc := range []struct {
		name           string
		source         work.Source
		shutdown, stop bool
		ok             bool // the run returns without an error
		state          work.State
		reason         string
	}{
		{"assignment", work.SourceAssignment, true, false, false, work.StateFailed, work.ReasonAssignmentInterrupted},
		{"assignment that has finished", work.SourceAssignment, true, false, true, work.StateSucceeded, "completed"},
		{"webhook", work.SourceWebhook, true, false, false, work.StateFailed, work.SafeReason(own)},
		{"schedule", work.SourceSchedule, true, false, false, work.StateFailed, work.SafeReason(own)},
		{"step of a routine", work.SourcePipelineStep, true, false, false, work.StateFailed, work.SafeReason(own)},
		{"assignment that fails by itself", work.SourceAssignment, false, false, false, work.StateFailed, work.SafeReason(own)},
		{"assignment a person stopped", work.SourceAssignment, true, true, false, work.StateCancelled, "runtime confirmed stopped after a cancel request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.rt.classifyAs = OutcomeFailed
			r := h.accept("shutdown-assignment")
			a, err := h.store.Claim(t.Context(), work.ClaimOptions{LeaseOwner: "owner"})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.store.Transition(t.Context(), work.TransitionRequest{WorkID: r.WorkID, RunID: a.RunID, Generation: a.Generation, To: work.StateRunning}); err != nil {
				t.Fatal(err)
			}
			if tc.stop {
				if _, err := h.store.RequestCancel(t.Context(), r.WorkID, "user", "stop"); err != nil {
					t.Fatal(err)
				}
			}
			item := *a.Item
			item.Source = tc.source
			assignment := Assignment{Item: &item, RunID: a.RunID, Generation: a.Generation}
			live := &liveAttempt{assignment: assignment, locator: h.rt.Locator(assignment), cancel: func() {}}
			d := New(h.store, h.rt, nil, h.cfg, quiet())
			runErr := errors.New(own)
			if tc.ok {
				runErr = nil
			}
			if tc.shutdown {
				done := make(chan error, 1)
				done <- runErr
				d.shutdownAttempt(live, done)
			} else {
				d.settle(context.Background(), live, runErr)
			}
			it, err := h.store.Get(t.Context(), r.WorkID)
			if err != nil || it.State != tc.state || it.StateReason != tc.reason {
				t.Fatalf("work = %s %q, %v, want %s %q", it.State, it.StateReason, err, tc.state, tc.reason)
			}
		})
	}
}
