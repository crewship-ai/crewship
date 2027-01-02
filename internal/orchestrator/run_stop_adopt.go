package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// WorkCancelOrigin marks a run whose work was cancelled: its issue was stopped,
// or a schedule's or webhook's work was. Nobody stopped the agent itself.
const WorkCancelOrigin = "work_cancel"

// WorkCancel is an accepted cancel as the work ledger keeps it.
type WorkCancel struct {
	// Origin is WorkCancelOrigin, or "agent_stop" for a stop of the agent.
	Origin string
	At     time.Time
	// Started: the agent's process was seen. Otherwise only the record of the
	// run can tell whether the runtime was asked to start one.
	Started bool
}

// AdoptWorkCancel hands a cancel that an earlier server had accepted over to the
// run's own record. Boot recovery then proves the end of the run, or ends it if
// it lives, as for any stop that a restart cut off. It belongs to boot. The
// record keeps everything else, above all the mark of a start nobody confirmed.
// Asking again changes nothing, and neither does a run that has no such process.
func (o *Orchestrator) AdoptWorkCancel(ctx context.Context, expected RunState, cancel WorkCancel) (RunState, error) {
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return expected, errors.New("state provider cannot atomically take over a cancel")
	}
	if _, owned := o.agentRuns.Load(expected.ID); owned {
		return expected, nil
	}
	adopted := expected
	err := atomic.Update(ctx, "agent_runs", expected.ID, func(raw []byte) ([]byte, error) {
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if !SameRecoveredIdentity(current, expected) || !current.takesCancel(cancel) {
			return raw, nil
		}
		// The earlier server may have seen the process end, but not have told
		// the ledger. The end is proven again, and then all of it is settled.
		current.Status = "running"
		current.StopRequest = &RunStopRequest{Origin: cancel.Origin, At: time.Now().UTC()}
		adopted = current
		return json.Marshal(current)
	})
	if err != nil {
		return expected, err
	}
	return adopted, nil
}

func (r RunState) takesCancel(cancel WorkCancel) bool {
	switch r.Status {
	case "running", "error", "cancelled":
	default:
		return false // it completed: what it did is a result, not a cancel
	}
	if r.Output != nil || r.StopJournalPending {
		return false
	}
	if !cancel.Started && r.StartingExecID == "" && r.ExecID == "" {
		return false // nothing says what became of its start
	}
	if r.StopRequest == nil {
		return true
	}
	// A stop that had failed gives way to a cancel accepted after it.
	return cancel.Origin == WorkCancelOrigin && r.Status == "running" && !r.StopUnderWay() && cancel.At.After(r.StopRequest.At)
}

// StopEndsRoutines reports whether the routines that the run started end with
// it. They do when a person stopped the run or its agent. Cancelled work ends
// only its own run, before a restart and after it.
func (o *Orchestrator) StopEndsRoutines(ctx context.Context, runID string) (bool, error) {
	stopped, err := o.StopRecorded(ctx, runID)
	if err != nil || !stopped {
		return false, err
	}
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil || len(raw) == 0 {
		return false, err
	}
	var run RunState
	if err := json.Unmarshal(raw, &run); err != nil {
		return false, err
	}
	return run.StopRequest != nil && run.StopRequest.Origin != WorkCancelOrigin, nil
}
