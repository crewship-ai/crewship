package pipeline

import (
	"context"
	"fmt"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"testing"
)

func TestRoutineOperationKeyDistinguishesForeachItemsAndSurvivesRetry(t *testing.T) {
	first := context.WithValue(context.Background(), executionContextKey{}, executionContext{id: "attempt-one", path: "/loop/items/0/write"})
	retry := context.WithValue(context.Background(), executionContextKey{}, executionContext{id: "attempt-two", path: "/loop/items/0/write"})
	second := context.WithValue(context.Background(), executionContextKey{}, executionContext{id: "attempt-three", path: "/loop/items/1/write"})
	if routineOperationKey(first, "run", "write") != routineOperationKey(retry, "run", "write") {
		t.Fatal("retry changed key")
	}
	if routineOperationKey(first, "run", "write") == routineOperationKey(second, "run", "write") {
		t.Fatal("different foreach items collapse")
	}
}

func TestRoutineChildUnconfirmedDetachedRunIsNotRecordedTerminal(t *testing.T) {
	resolver := &orchCovResolver{}
	runner := &OrchestratorRunner{resolver: resolver}
	for _, unsettled := range []error{orchestrator.ErrDetachedStillRunning, orchestrator.ErrHostCaptureUnconfirmed} {
		if err := runner.recordChildTerminal(t.Context(), "child", fmt.Errorf("wrapped: %w", unsettled), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(resolver.terminalStatuses) != 0 {
		t.Fatal("unconfirmed detached run ended")
	}
	if err := runner.recordChildTerminal(t.Context(), "child", nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(resolver.terminalStatuses) != 1 || resolver.terminalStatuses[0] != "COMPLETED" {
		t.Fatal("confirmed completion missing")
	}
}

// The agent of a cancelled routine was cancelled too. One that failed on its
// own, while nobody cancelled anything, has failed.
func TestRoutineChildOfACancelledRunIsCancelled(t *testing.T) {
	resolver := &orchCovResolver{}
	runner := &OrchestratorRunner{resolver: resolver}
	ctx, cancel := context.WithCancel(t.Context())
	ended := fmt.Errorf("run cancelled: %w", context.Canceled)
	if err := runner.recordChildTerminal(ctx, "child", ended, "", ""); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := runner.recordChildTerminal(ctx, "child", ended, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(resolver.terminalStatuses); got != "[FAILED CANCELLED]" {
		t.Fatalf("recorded %s", got)
	}
}
