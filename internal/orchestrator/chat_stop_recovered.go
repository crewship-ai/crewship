package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// ChatStopOrigin marks a recovered chat turn the user stopped after a server
// restart had already lost its stream.
const ChatStopOrigin = "chat_stop"

// ErrRunNotRecovered reports that runID has no recovered runtime record this
// process could stop: it is live here, already ended, or was never recorded.
var ErrRunNotRecovered = errors.New("run has no recovered runtime to stop")

// ErrRunEndedUnstopped reports a run that is gone although no stop signal ever
// reached it: it ended by itself, and its result is not known.
var ErrRunEndedUnstopped = errors.New("the run had ended without the stop")

// StopRecoveredChatRun stops the exact runtime of a chat turn that an earlier
// server process started, or whose stop this one could not confirm. Like an agent stop of a recovered run, it signals
// only the recorded location and records the stop only after the provider
// confirms absence, so the history projection can settle the turn.
func (o *Orchestrator) StopRecoveredChatRun(ctx context.Context, runID string) error {
	if o.state == nil || !ValidRunID(runID) {
		return ErrRunNotRecovered
	}
	if _, owned := o.agentRuns.Load(runID); owned {
		return ErrRunNotRecovered
	}
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return ErrRunNotRecovered
	}
	var state RunState
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("%w: decode recovered run %s: %w", ErrRunNotRecovered, runID, err)
	}
	// The record of a protected run can have ended while its turn still waits.
	protected := state.Output != nil && state.Output.Version == 2
	if state.ID != runID || state.Status != "running" && !protected || state.ContainerID == "" || state.AgentSlug == "" {
		return ErrRunNotRecovered
	}
	return o.stopRecoveredRun(ctx, state, ChatStopOrigin)
}

// stopRecoveredRun stops a run whose invocation this process does not own. Only
// a delivered signal makes its end a stop; a run that was gone, or ended by
// itself, is recorded as such and reported as ErrRunEndedUnstopped.
func (o *Orchestrator) stopRecoveredRun(ctx context.Context, state RunState, origin string) error {
	runID := state.ID
	location := RunLocation{ContainerID: state.ContainerID, AgentSlug: state.AgentSlug, RunID: runID, Managed: state.ManagedLaunch != nil}
	o.recordStopRequest(runID, origin) // state keeps what was known before
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	e.asked = true
	e.mu.Unlock()
	for {
		stopped, err := o.StopRunAt(ctx, location)
		if errors.Is(err, errStartNotRuledOut) {
			err = nil // it may appear yet, and then this stop has to end it
		}
		if err != nil {
			if errors.Is(err, ErrStopRefused) && o.RunStopState(runID) == StopStateUnsupported {
				err = errors.Join(ErrStopUnsupported, err)
			}
			o.noteStopState(runID, stopStateOf(err))
			return err
		}
		if stopped && origin == ChatStopOrigin && state.Output != nil && state.Output.Version == 2 {
			// Ending the record now would lose a finished reply for good.
			if _, readErr := o.ReadRetainedRunResult(ctx, state); CaptureUnreadable(readErr) {
				o.noteStopState(runID, StopStateUnconfirmed)
				return fmt.Errorf("stop recovered run %s: %w: %w: %w", runID, ErrStopNotConfirmed, ErrEndedCaptureUnreadable, readErr)
			}
		}
		if stopped {
			err := o.persistEndedRun(ctx, state, origin)
			if !errors.Is(err, ErrRunEndedUnstopped) {
				return err
			}
			// The agent is gone, but nobody may be told a clean end before
			// somebody looked for what it left behind.
			o.stopAndLook(ctx, location)
			if o.recordedAsStopped(ctx, runID) {
				return nil // the hold of its start had counted this stop
			}
			return err
		}
		select {
		case <-ctx.Done():
			o.noteStopState(runID, StopStateUnconfirmed)
			return fmt.Errorf("stop recovered run %s: %w: %w", runID, ErrStopNotConfirmed, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (o *Orchestrator) recordedAsStopped(ctx context.Context, runID string) bool {
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	var run RunState
	return err == nil && len(raw) > 0 && json.Unmarshal(raw, &run) == nil && run.Status == "cancelled" && run.StopRequest != nil
}

// persistEndedRun records the proven end of a run nobody here owns: as a stop
// when a signal had reached it or its container is gone, else as an end of its
// own with an unknown result, which it reports as ErrRunEndedUnstopped.
func (o *Orchestrator) persistEndedRun(ctx context.Context, state RunState, origin string) error {
	if o.stopDelivered(state.ID) {
		// The stop saw the processes under the agent, not one that had left
		// them while the earlier server ran.
		if !o.runLeftNothing(ctx, state) {
			o.noteCommandsLeft(state.ID)
		}
		return o.persistStoppedRunWithOrigin(ctx, state, origin)
	}
	if state.StopUnderWay() {
		if !o.runLeftNothing(ctx, state) {
			o.noteCommandsLeft(state.ID) // a restart cut that stop off, see recoveredEnd
		}
		return o.persistStoppedRunWithOrigin(ctx, state, state.StopRequest.Origin)
	}
	// A container that is gone took the run with it; it did not finish.
	if absent, err := o.containerRuntimeAbsent(ctx, state.ContainerID); err == nil && absent {
		return o.persistStoppedRunWithOrigin(ctx, state, origin)
	}
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return errors.New("state provider cannot atomically persist ended run")
	}
	if _, _, err := o.persistDetachedTerminal(atomic, state.ID, "error", DetachedConfirmedGoneOrigin); err != nil {
		return err
	}
	return ErrRunEndedUnstopped
}

// StopParkedChatRun stops what may still work for a direct chat turn whose
// outcome was lost. The caller has checked that the ledger holds the turn. Its
// record is not running. The end of the agent itself must be proven, else the
// stop is reported as unconfirmed and the turn stays as it is. A command it left
// does not hold the chat, as in StopRecoveredChatRun: it may run on purpose. It
// is noted, and the person is told to check what the agent did.
func (o *Orchestrator) StopParkedChatRun(ctx context.Context, state RunState) error {
	if o.state == nil || !state.DirectChatError() || o.RunLocallyOwned(state.ID) {
		return ErrRunNotRecovered
	}
	if state.AgentSlug == "" {
		// Nothing tells how its session is called, so the agent can neither be
		// signalled nor be found missing. Only the end of its container counts.
		absent, err := o.containerRuntimeAbsent(ctx, state.ContainerID)
		if err != nil || !absent {
			o.noteStopState(state.ID, StopStateUnconfirmed)
			return errors.Join(fmt.Errorf("stop parked run %s: %w", state.ID, ErrStopNotConfirmed), err)
		}
		return o.persistParkedStop(ctx, state)
	}
	e := o.stopEscalationFor(state.ID)
	e.mu.Lock()
	e.asked = true
	e.mu.Unlock()
	location := RunLocation{ContainerID: state.ContainerID, AgentSlug: state.AgentSlug, RunID: state.ID, Managed: state.ManagedLaunch != nil}
	for {
		stopped, err := o.StopRunAt(ctx, location)
		if err != nil {
			if errors.Is(err, ErrStopRefused) && o.RunStopState(state.ID) == StopStateUnsupported {
				err = errors.Join(ErrStopUnsupported, err)
			}
			o.noteStopState(state.ID, stopStateOf(err))
			return err
		}
		if stopped {
			break
		}
		select {
		case <-ctx.Done():
			o.noteStopState(state.ID, StopStateUnconfirmed)
			return fmt.Errorf("stop parked run %s: %w: %w", state.ID, ErrStopNotConfirmed, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !o.runLeftNothing(ctx, state) {
		o.noteCommandsLeft(state.ID)
	}
	return o.persistParkedStop(ctx, state)
}

// persistParkedStop records the proven end of a parked turn: as a stop when a
// signal had reached it or a command is left, else as an end with an unknown
// result.
func (o *Orchestrator) persistParkedStop(ctx context.Context, state RunState) error {
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return errors.New("state provider cannot atomically persist ended run")
	}
	left, changed := o.StopLeftCommands(state.ID), false
	stopped := left || o.stopDelivered(state.ID)
	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	err := atomic.Update(ctx, "agent_runs", state.ID, func(raw []byte) ([]byte, error) {
		changed = false
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if !SameRecoveryCandidate(current, state) {
			return raw, nil // the sweep was faster, or the record is another run's
		}
		current.LastActivity, current.StopJournalPending = time.Now(), true
		current.StopOrigin, current.CommandMayFinish = DetachedConfirmedGoneOrigin, left
		if stopped {
			current.Status, current.StopOrigin = "cancelled", ChatStopOrigin
		}
		changed = true
		return json.Marshal(current)
	})
	if err != nil {
		return err
	}
	if !changed || !stopped {
		return ErrRunEndedUnstopped
	}
	return nil
}
