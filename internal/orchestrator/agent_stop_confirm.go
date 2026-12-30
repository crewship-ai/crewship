package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// ConfirmAgentStop reports whether the agent stop that ended the run at location
// is proven and recorded, for the owner of the work the run belonged to. It asks
// for the same proof as the stop itself and answers only once RunAgent returned.
//
// An absent process alone is not enough: the run has to be recorded as cancelled
// by that stop, and nothing it had started may be left. false without an error
// says that a command may still finish.
func (o *Orchestrator) ConfirmAgentStop(ctx context.Context, location RunLocation) (bool, error) {
	runID := location.RunID
	o.stopRequests.mu.Lock()
	r := o.stopRequests.runs[runID]
	asked := r != nil && r.done
	gone := asked && r.gone
	o.stopRequests.mu.Unlock()
	if !asked {
		return false, fmt.Errorf("run %s: %w: nobody asked to stop it", runID, ErrStopNotConfirmed)
	}
	if !gone {
		if err := o.agentStopRecorded(ctx, runID); err != nil {
			return false, err
		}
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			stopped, err := o.StopRunAt(ctx, location)
			if err == nil && stopped {
				break
			}
			select {
			case <-ctx.Done():
				return false, fmt.Errorf("run %s: %w: %w", runID, ErrStopNotConfirmed, ctx.Err())
			case <-tick.C:
			}
		}
	}
	o.awaitStoppedRoutinesUntil(runID, routineDeadline(ctx))
	o.awaitLeftoversLook(runID)
	return !o.StopLeftCommands(runID), nil
}

func (o *Orchestrator) agentStopRecorded(ctx context.Context, runID string) error {
	if o.state == nil {
		return fmt.Errorf("%w: no runtime ownership store", ErrRuntimeUnavailable)
	}
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil {
		return fmt.Errorf("%w: read run %s: %w", ErrRuntimeUnavailable, runID, err)
	}
	var run RunState
	if len(raw) == 0 || json.Unmarshal(raw, &run) != nil ||
		run.Status != "cancelled" || run.StopRequest == nil || run.StopRequest.State != "" {
		return fmt.Errorf("run %s: %w: its stop is not recorded", runID, ErrStopNotConfirmed)
	}
	return nil
}
