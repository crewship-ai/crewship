package work

import (
	"errors"
	"testing"
)

func TestStoppedRunWithAnUncertainRestIsCancelledAndSaysSo(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	receipt := accept(t, s, db, backgroundReq("agent"))
	a, err := s.Claim(ctx, ClaimOptions{LeaseOwner: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	move := func(req TransitionRequest) error {
		req.WorkID, req.RunID, req.Generation = receipt.WorkID, a.RunID, a.Generation
		return s.Transition(ctx, req)
	}
	if err := move(TransitionRequest{To: StateRunning}); err != nil {
		t.Fatal(err)
	}
	if err := s.StageRunResult(ctx, receipt.WorkID, a.RunID, a.Generation, RunResult{}); err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]TransitionRequest{
		"settled work":  {To: StateCancelled, StoppedRunCancelled: true},
		"proven end":    {To: StateNeedsReconciliation, StoppedRunCancelled: true, RuntimeEndConfirmed: true},
		"also a failed": {To: StateNeedsReconciliation, StoppedRunCancelled: true, StoppedRunFailed: true},
	} {
		if err := move(req); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := move(TransitionRequest{To: StateNeedsReconciliation, Reason: ReasonStoppedUnclear, StoppedRunCancelled: true}); err != nil {
		t.Fatal(err)
	}
	p, _, err := s.RunProjection(ctx, a.RunID)
	if err != nil || !p.Ready || p.Status != "CANCELLED" || p.Result.Metadata["command_may_finish"] != true {
		t.Fatalf("projection=%+v err=%v", p, err)
	}
	if got := SafeReason(ReasonStoppedUnclear); got != ReasonStoppedUnclear {
		t.Fatalf("the reason is stored as %q", got)
	}
}
