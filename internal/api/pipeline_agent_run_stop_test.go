package api

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// stopSignals stands for the orchestrator's memory of stop requests.
type stopSignals map[string]chan struct{}

func (s stopSignals) of(run string) <-chan struct{} { return s[run] }

func newStopSignals() stopSignals {
	return stopSignals{"ar-source": make(chan struct{}), "ar-source-2": make(chan struct{})}
}

func (r *agentRunRig) statusOf(runID string) (status string) {
	_ = r.db.QueryRow(`SELECT status FROM pipeline_runs WHERE id=?`, runID).Scan(&status)
	return status
}

// The agent's process waits for the routine it started, so its run is recorded
// as ended only after the routine. The stop must not wait for that record.
func TestAgentRunStopsWhileItsAgentStillWaitsForIt(t *testing.T) {
	r := newAgentRunRig(t)
	r.hold = make(chan struct{})
	r.serve(false)
	execOrFatal(t, r.db, `UPDATE pipelines SET definition_json=?`, strings.Replace(agentRunSendDef, `"concurrency_key":"one","max_concurrent":1,`, "", 1))
	signals := newStopSignals()
	r.h.SetAgentStopSignal(signals.of)
	first := r.call(nil)
	second := r.call(map[string]any{"inputs": map[string]any{"b": 3}})
	other := r.callAs(t.Context(), "ar-agent", "ar-source-2", nil)
	r.eventually("three sendings", func() bool { return r.sends.Load() == 3 })

	agentEnded := make(chan struct{})
	go func() {
		defer close(agentEnded)
		for r.statusOf(first.RunID) == "running" && t.Context().Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}()
	close(signals["ar-source"])
	r.eventually("the end of both routines", func() bool {
		return r.statusOf(first.RunID) == "cancelled" && r.statusOf(second.RunID) == "cancelled"
	})
	<-agentEnded
	time.Sleep(100 * time.Millisecond) // several looks of the third routine's watcher
	if got := r.statusOf(other.RunID); got != "running" {
		t.Fatalf("the routine of another run is %s", got)
	}
	close(r.hold)
	r.eventually("the end of the other routine", func() bool { return r.statusOf(other.RunID) == "completed" })
}

// The stop comes just before the routine is registered, or before it is even
// asked for. Nothing of it happens.
func TestAgentRunAfterTheStopDoesNothing(t *testing.T) {
	for _, when := range []string{"before the request", "before it is registered"} {
		t.Run(when, func(t *testing.T) {
			r := newAgentRunRig(t)
			r.serve(false)
			r.h.agentStopEvery = time.Hour // only the request itself can stop it
			signals := newStopSignals()
			r.h.SetAgentStopSignal(signals.of)
			gate, cancelled := make(chan struct{}), new(atomic.Bool)
			r.h.beforeAgentRun = func(ctx context.Context) {
				context.AfterFunc(ctx, func() { cancelled.Store(true) })
				<-gate
			}
			if when == "before the request" {
				close(signals["ar-source"])
			}
			r.mustBeUnconfirmed(r.call(nil))
			if when != "before the request" {
				close(signals["ar-source"])
			}
			r.eventually("the stop at the start", cancelled.Load)
			close(gate)
			if !waitForBackgroundWork(20 * time.Second) {
				t.Fatal("the start did not end")
			}
			r.mustRows(0)
			r.mustSend(0)
		})
	}
}

// The stopped agent run learns when its routine has ended, and whether a script
// of it could not be.
func TestAgentRunReportsWhatItsStopLeft(t *testing.T) {
	for _, stays := range []bool{false, true} {
		r := newAgentRunRig(t)
		r.hold = make(chan struct{})
		r.serve(false)
		signals := newStopSignals()
		r.h.SetAgentStopSignal(signals.of)
		reports := make(chan bool, 2)
		r.h.SetAgentStopFollower(func(run string) func(bool) {
			if run != "ar-source" {
				t.Errorf("follows %q", run)
			}
			return func(left bool) { reports <- left }
		})
		r.h.beforeAgentRun = func(ctx context.Context) {
			if stays {
				pipeline.NoteLeftover(ctx)
			}
		}
		first := r.call(nil)
		r.eventually("the sending", func() bool { return r.sends.Load() == 1 })
		if len(reports) != 0 {
			t.Fatal("reported as ended while it runs")
		}
		close(signals["ar-source"])
		if got := <-reports; got != stays {
			t.Fatalf("leftover = %v, want %v", got, stays)
		}
		if got := r.statusOf(first.RunID); got != "cancelled" {
			t.Fatalf("reported before its record: %s", got)
		}
	}
}
