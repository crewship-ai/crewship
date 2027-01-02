package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// RunInHand reports whether this process runs runID or waits for its end.
func (o *Orchestrator) RunInHand(runID string) bool {
	return o.RunLocallyOwned(runID) || o.runHeld(runID)
}

// RecordUnclosedEnd marks the record of a run that has ended for the history
// projection, because its own server never closed its chat turn. The caller has
// checked that nobody does so any more. A stopped run keeps its stop, with the
// usual look for what it left. Of a completed one the reply was lost, so its
// result is not known.
func (o *Orchestrator) RecordUnclosedEnd(ctx context.Context, expected RunState) (RunState, bool, error) {
	mayFinish := expected.Status == "cancelled" && (o.StopLeftCommands(expected.ID) || !o.runLeftNothing(ctx, expected))
	return o.changeUnclosed(ctx, expected, func(r *RunState) {
		r.StopJournalPending = true
		if r.Status == "completed" {
			r.Status, r.StopOrigin = "error", DetachedConfirmedGoneOrigin
			return
		}
		r.CommandMayFinish = r.CommandMayFinish || mayFinish
		if r.StopOrigin == "" && r.StopRequest != nil {
			r.StopOrigin = r.StopRequest.Origin
		}
		if r.StopOrigin == "" {
			r.StopOrigin = ChatStopOrigin // the request was not stored; only this turn is known to have been stopped
		}
	})
}

// RecordLostRun turns the running record of a run that this process no longer
// has in hand into one whose outcome was lost.
func (o *Orchestrator) RecordLostRun(ctx context.Context, expected RunState) error {
	if expected.Output != nil {
		return nil
	}
	_, _, err := o.changeUnclosed(ctx, expected, func(r *RunState) { r.Status = "error" })
	return err
}

func (o *Orchestrator) changeUnclosed(ctx context.Context, expected RunState, change func(*RunState)) (RunState, bool, error) {
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return expected, false, errors.New("state provider cannot atomically record an ended run")
	}
	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	if o.RunInHand(expected.ID) {
		return expected, false, nil
	}
	result, changed := expected, false
	err := atomic.Update(ctx, "agent_runs", expected.ID, func(raw []byte) ([]byte, error) {
		changed = false
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if current.Status != expected.Status || current.StopJournalPending || !SameRecoveredIdentity(current, expected) {
			return raw, nil
		}
		change(&current)
		current.LastActivity = time.Now()
		data, err := json.Marshal(current)
		result, changed = current, err == nil
		return data, err
	})
	return result, changed && err == nil, err
}
