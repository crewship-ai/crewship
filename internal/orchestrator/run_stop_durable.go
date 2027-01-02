package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// RunStopRequest is the durable trace of a person's stop, written before the
// first signal. A server that restarts in the middle of the stop would else
// tell the person that the restart had interrupted the reply, and ask them to
// send again what an ended agent has partly done.
type RunStopRequest struct {
	// Origin is ChatStopOrigin, RoutineStopOrigin, RoutineRestartOrigin,
	// TimeLimitOrigin or "agent_stop".
	Origin string    `json:"origin"`
	At     time.Time `json:"at"`
	// Ending: the container runtime was asked to end the agent's process. It
	// goes on doing so without the server.
	Ending bool `json:"ending,omitempty"`
	// State is the known result of an attempt that did not end the run
	// (StopStateRefused, ...). Empty while the attempt is under way.
	State string `json:"state,omitempty"`
}

// RoutineStopOrigin marks the agent of a routine step that has to end because
// its routine was cancelled. Nobody stopped that agent itself.
const RoutineStopOrigin = "routine_stop"

// RoutineRestartOrigin marks the agent of a routine step that an earlier server
// had started. Nobody takes its result any more: its routine starts the step
// again, or has ended as interrupted where routines are not resumed.
const RoutineRestartOrigin = "routine_restart"

// TimeLimitOrigin marks an agent that has to end because its time is over. That
// is a failure of the run, no cancellation.
const TimeLimitOrigin = "time_limit"

// Cancelled reports whether an end during that stop is a cancellation nobody
// else tells of: the routine, or whoever else ran the agent, was cancelled.
func (r RunState) Cancelled() bool {
	return r.StopUnderWay() && (r.StopRequest.Origin == RoutineStopOrigin || r.StopRequest.Origin == RoutineRestartOrigin)
}

// Ended reports whether the record says that the run is over.
func (r RunState) Ended() bool { return endedStatus(r.Status) }

// StopRecoveredStep asks that the agent run of a routine's step ends, because the
// routine was cancelled (RoutineStopOrigin) or its server is gone
// (RoutineRestartOrigin).
// It belongs to boot, before the recovered runs are looked at: they are ended
// there. A run that somebody has already asked to stop keeps that request.
func (o *Orchestrator) StopRecoveredStep(runID, origin string) (bool, error) {
	return o.storeStopRequest(runID, origin)
}

// ReopenCancelledRun takes the record of a run that a stop cancelled back to running. Its
// server died between that record and the rest: the chat, the work and the
// history still wait for the end. Boot recovery then proves the end and settles
// all of it, as for any run a restart cut off, or stops the run if it lives.
func (o *Orchestrator) ReopenCancelledRun(ctx context.Context, expected RunState) (RunState, error) {
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return expected, errors.New("state provider cannot atomically reopen a cancelled run")
	}
	reopened := expected
	err := atomic.Update(ctx, "agent_runs", expected.ID, func(raw []byte) ([]byte, error) {
		var current RunState
		if raw == nil {
			return nil, nil
		}
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if current.Status != "cancelled" || current.StopRequest == nil || current.StopJournalPending || current.Output != nil || !SameRecoveredIdentity(current, expected) {
			return raw, nil
		}
		current.Status = "running"
		current.StopRequest.State = "" // that stop did end the run
		reopened = current
		return json.Marshal(current)
	})
	if err != nil {
		return expected, err
	}
	return reopened, nil
}

// StopUnderWay reports a stop whose result no server has seen. While nobody
// knows whether the process started, no stop of it has a result.
func (r RunState) StopUnderWay() bool {
	return r.StopRequest != nil && (r.StopRequest.State == "" || r.StartingExecID != "")
}

// recoveredEnd turns a running record into that of a run proven gone after a
// restart. An end during a stop is that stop's: a stop which had failed is known
// as such, and one that had not reached the agent yet is repeated at boot.
// nothingLeft: none of the run's processes is left either.
// A direct chat error has lost its result, whether or not a server restarted.
func (r *RunState) recoveredEnd(nothingLeft bool) {
	unknownResult := r.Status == "error"
	r.Status, r.StopJournalPending, r.StopOrigin = "cancelled", true, "recovered_absence"
	if r.StopRequest == nil && !unknownResult {
		return
	}
	if r.StopUnderWay() {
		r.StopOrigin, r.CommandMayFinish = r.StopRequest.Origin, !nothingLeft
		return
	}
	r.Status, r.StopOrigin = "error", DetachedConfirmedGoneOrigin
}

func (o *Orchestrator) updateStopRequest(runID string, change func(*RunState)) {
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := atomic.Update(ctx, "agent_runs", runID, func(raw []byte) ([]byte, error) {
		var current RunState
		if raw == nil {
			return nil, nil
		}
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if current.Status != "running" {
			return raw, nil
		}
		change(&current)
		return json.Marshal(current)
	})
	if err != nil {
		// A stop is never held up by its own bookkeeping.
		o.logger.Warn("could not record the state of a stop; a restart now would not know of it", "run_id", runID, "error", err)
	}
}

func (o *Orchestrator) recordStopRequest(runID, origin string) {
	o.updateStopRequest(runID, func(r *RunState) {
		r.StopRequest = &RunStopRequest{Origin: origin, At: time.Now().UTC()}
	})
}

// noteStopRecorded is recordStopRequest for a caller that may come second.
func (o *Orchestrator) noteStopRecorded(runID, origin string) {
	o.updateStopRequest(runID, func(r *RunState) {
		if r.StopRequest == nil {
			r.StopRequest = &RunStopRequest{Origin: origin, At: time.Now().UTC()}
		}
	})
}

// storeStopRequest stores a stop before anybody is told that it was accepted.
// The record of a run that has just ended takes it too: what the run started
// must not go on after a restart. stored is false without a record, or a store
// that could keep one.
func (o *Orchestrator) storeStopRequest(runID, origin string) (stored bool, err error) {
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = atomic.Update(ctx, "agent_runs", runID, func(raw []byte) ([]byte, error) {
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		stored = true
		// A failed stop may be asked for again, one under way is that stop.
		if current.StopRequest == nil || current.Status == "running" && !current.StopUnderWay() {
			current.StopRequest = &RunStopRequest{Origin: origin, At: time.Now().UTC()}
		}
		return json.Marshal(current)
	})
	return stored && err == nil, err
}

// StopRecorded reports whether a person ever asked to stop the run, also when an
// earlier server process took the request, and whatever became of it.
func (o *Orchestrator) StopRecorded(ctx context.Context, runID string) (bool, error) {
	if o.state == nil {
		return false, nil
	}
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil || len(raw) == 0 {
		return false, err
	}
	var run RunState
	if err := json.Unmarshal(raw, &run); err != nil {
		return false, err
	}
	return run.StopRequest != nil, nil
}

func (o *Orchestrator) recordStopEnding(runID string) {
	o.updateStopRequest(runID, func(r *RunState) {
		if r.StopRequest != nil {
			r.StopRequest.Ending = true
		}
	})
}

// recordedStopState is RunStopState for a stop of an earlier server process.
func (o *Orchestrator) recordedStopState(runID string) string {
	if o.state == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	var run RunState
	if err != nil || len(raw) == 0 || json.Unmarshal(raw, &run) != nil || run.Status != "running" || run.StopRequest == nil {
		return ""
	}
	if run.StopUnderWay() {
		return StopStateUnconfirmed
	}
	return run.StopRequest.State
}

// ResumeStop finishes the stop that an earlier server process had begun. While
// the runtime may still be ending the agent it only looks; after that it stops
// the run like a person would. gone asks whether the run is over.
func (o *Orchestrator) ResumeStop(ctx context.Context, run RunState, gone func(context.Context) bool) error {
	if !run.StopUnderWay() {
		return nil
	}
	if run.StopRequest.Ending {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for time.Since(run.StopRequest.At) < runtimeEndTimeout {
			if gone(ctx) {
				_, err := o.RecordRecoveredAbsence(ctx, run.ID, run)
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
			}
		}
		run.StopRequest = nil // it did not work: what ends the run from here on is not that attempt
	}
	return o.stopRecoveredRun(ctx, run, originOr(run.StopRequest, ChatStopOrigin))
}

func originOr(r *RunStopRequest, fallback string) string {
	if r == nil {
		return fallback
	}
	return r.Origin
}
