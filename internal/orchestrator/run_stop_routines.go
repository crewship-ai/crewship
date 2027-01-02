package orchestrator

import (
	"context"
	"sync"
	"time"
)

// routineStopWait covers a routine's own bound for ending its script. A run
// that a person stopped is reported only after the routines it had started have
// ended too, or after this time.
const routineStopWait = 7 * time.Second

// FollowStop registers a routine that ends with the agent run runID when a
// person stops that run. The caller reports its end once: mayFinish says that a
// script or agent of the routine could not be ended and may work on.
func (o *Orchestrator) FollowStop(runID string) (ended func(mayFinish bool)) {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	r := o.stopRequests.entry(runID)
	r.routines++
	var once sync.Once
	return func(mayFinish bool) {
		once.Do(func() {
			o.stopRequests.mu.Lock()
			defer o.stopRequests.mu.Unlock()
			r.routines--
			r.left = r.left || (mayFinish && r.done)
		})
	}
}

// awaitStoppedRoutines waits for the routines of a run a person stopped. One that
// does not end in time counts as work that may go on.
func (o *Orchestrator) awaitStoppedRoutines(runID string) {
	o.awaitStoppedRoutinesUntil(runID, time.Now().Add(routineStopWait))
}

// routineDeadline is that bound for a caller whose own time is limited. The end
// of the agent is known by then; its answer must not be lost to a routine.
func routineDeadline(ctx context.Context) time.Time {
	deadline := time.Now().Add(routineStopWait)
	if own, ok := ctx.Deadline(); ok && own.Add(-time.Second).Before(deadline) {
		deadline = own.Add(-time.Second)
	}
	return deadline
}

func (o *Orchestrator) awaitStoppedRoutinesUntil(runID string, deadline time.Time) {
	for ; ; time.Sleep(50 * time.Millisecond) {
		o.stopRequests.mu.Lock()
		r := o.stopRequests.runs[runID]
		waiting := r != nil && r.done && r.routines > 0
		if waiting && !time.Now().Before(deadline) {
			r.left, waiting = true, false
		}
		o.stopRequests.mu.Unlock()
		if !waiting {
			return
		}
	}
}
