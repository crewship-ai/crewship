package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// refusingRunner is an agent whose container refuses every signal; only its own
// run, once cancelled, can have the runtime end it.
type refusingRunner struct {
	agentRunner
	gone  atomic.Bool
	stops atomic.Int32
}

func (r *refusingRunner) StopRunAt(context.Context, orchestrator.RunLocation) (bool, error) {
	r.stops.Add(1)
	if r.gone.Load() {
		return true, nil
	}
	return false, orchestrator.ErrStopRefused
}

// Runs of webhooks, schedules and assignments are stopped by the dispatcher. It
// used to signal in vain, park the work and leave the agent working.
func TestDispatchedRunIsEndedThroughTheRuntime(t *testing.T) {
	for _, tc := range []struct {
		name string
		ends bool
	}{{"the runtime ends it", true}, {"it cannot be ended", false}} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &refusingRunner{}
			rt := NewWebhookRuntime(&WebhookHandler{orch: runner})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			launch := &webhookLaunch{cancel: cancel, requested: true, confirmed: true,
				location: &orchestrator.RunLocation{RunID: "refused", ContainerID: "c", AgentSlug: "a"}}
			rt.launches.Store("refused", launch)
			go func() { // the run itself
				<-ctx.Done()
				time.Sleep(100 * time.Millisecond)
				runner.gone.Store(tc.ends)
				launch.mu.Lock()
				launch.returned = true
				launch.mu.Unlock()
			}()
			wait, done := context.WithTimeout(t.Context(), 5*time.Second)
			defer done()
			second := make(chan bool, 1)
			go func() {
				<-ctx.Done()
				stopped, _ := rt.Stop(wait, "agent-run:refused")
				second <- stopped
			}()
			stopped, err := rt.Stop(wait, "agent-run:refused")
			if stopped != tc.ends || (err == nil) != tc.ends || (!tc.ends && !errors.Is(err, orchestrator.ErrStopRefused)) {
				t.Fatalf("stopped=%v err=%v", stopped, err)
			}
			if got := <-second; got != tc.ends {
				t.Fatalf("a stop repeated meanwhile says %v", got)
			}
			if n := runner.stops.Load(); n != 3 { // the first, and each one after the return
				t.Fatalf("%d signals; none may enter the container while the runtime ends the run", n)
			}
		})
	}
}
