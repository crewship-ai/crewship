package orchestrator

import (
	"log/slog"
	"testing"
	"time"
)

// A container on its way down still has processes: it proves no run's end, but
// a run that failed in it did lose its workspace, and saying so needs no wait.
func TestStoppingContainer(t *testing.T) {
	o := New(outcomeContainer{state: "stopping"}, newMemState(), slog.New(slog.DiscardHandler))
	if absent, err := o.containerRuntimeAbsent(t.Context(), "c"); err != nil || absent {
		t.Fatalf("absent = %v, err = %v; a stopping container still runs processes", absent, err)
	}
	start := time.Now()
	if !o.containerGoneAfterExit(t.Context(), "c", 137) {
		t.Error("a run killed with its stopping container was not reported as a stopped workspace")
	}
	if took := time.Since(start); took >= containerGoneInterval {
		t.Errorf("took %v, want an answer from the first look", took)
	}
	if o.containerGoneAfterExit(t.Context(), "c", 0) {
		t.Error("a clean exit was reported as a stopped workspace")
	}
}
