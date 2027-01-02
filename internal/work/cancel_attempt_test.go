package work

import (
	"errors"
	"testing"
	"time"
)

// The end of one attempt says nothing about the next one, and must not end it.
func TestCancelOfAnAttemptLeavesItsSuccessorAlone(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	r := accept(t, s, db, backgroundReq("agent-jamie"))
	first, err := s.Claim(ctx, ClaimOptions{LeaseOwner: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	startRuntime(t, s, r.WorkID, first, "crew-1/tmux:first")
	if err := s.Transition(ctx, TransitionRequest{WorkID: r.WorkID, RunID: first.RunID, Generation: first.Generation, To: StateRetryWait, Reason: "again"}); err != nil {
		t.Fatal(err)
	}
	stale := func(when string, want State) {
		t.Helper()
		err := s.RequestCancelOfAttempt(ctx, r.WorkID, first.RunID, first.Generation, "agent_stop", ReasonAgentStopped)
		if !errors.Is(err, ErrStaleGeneration) && !errors.Is(err, ErrNotBound) {
			t.Fatalf("%s: cancel of the first attempt = %v", when, err)
		}
		if it, err := s.Get(ctx, r.WorkID); err != nil || it.State != want {
			t.Fatalf("%s: work = %+v %v, want %s", when, it, err, want)
		}
	}
	stale("waiting for the next attempt", StateRetryWait)
	clock.Advance(24 * time.Hour)
	second, err := s.Claim(ctx, ClaimOptions{LeaseOwner: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	startRuntime(t, s, r.WorkID, second, "crew-1/tmux:second")
	stale("while the next attempt runs", StateRunning)
	if asked, err := s.CancelRequested(ctx, second.RunID); err != nil || asked {
		t.Fatalf("the next attempt was asked to end: %v %v", asked, err)
	}
	if err := s.RequestCancelOfAttempt(ctx, r.WorkID, second.RunID, second.Generation, "agent_stop", ReasonAgentStopped); err != nil {
		t.Fatal(err)
	}
	if asked, err := s.CancelRequested(ctx, second.RunID); err != nil || !asked {
		t.Fatalf("the current attempt was not asked: %v %v", asked, err)
	}
}
