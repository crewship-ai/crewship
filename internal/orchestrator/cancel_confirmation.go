package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/crewship-ai/crewship/internal/runoutput"
)

// ErrStopRefused reports a stop signal the container's system did not let
// through. The agent goes on working; repeating the same signal changes nothing.
var ErrStopRefused = errors.New("the container's security rules refused the stop signal")

// ErrStopUnsupported joins ErrStopRefused when nothing outside the container is
// verified to end this CLI on this runtime either, so nothing was tried.
var ErrStopUnsupported = errors.New("stopping this agent is not verified on this container runtime")

// confirmLegacyRunStop never treats a tmux acknowledgement as proof that the
// original provider exec exited. Both identities must be confirmed under one
// bounded context, before capacity or credentials may be released.
func (o *Orchestrator) confirmLegacyRunStop(ctx context.Context, location RunLocation, execID string) (bool, int, error) {
	if execID == "" {
		return false, 0, errors.New("cancelled execution has no inspectable ID")
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		stopped, code, err := o.legacyRunStoppedOnce(ctx, location, execID)
		// A group leader can exit before the last child. During that gap
		// the managed probe reports UNKNOWN. Keep the same bounded stop
		// context and require both proofs again before releasing the chat.
		if stopped || (err != nil && !errors.Is(err, errStopProbeUnknown)) {
			return stopped, code, err
		}
		select {
		case <-ctx.Done():
			return false, 0, errors.Join(ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

// stopDetachedRun repeats the stop of a run nobody watches any more until the
// run is gone. One attempt sends one signal, and only a later attempt goes from
// TERM to KILL. ctx bounds it, and so does the monitoring budget that ran out.
func (o *Orchestrator) stopDetachedRun(ctx context.Context, location RunLocation) (bool, error) {
	budget := time.NewTimer(o.monitoringBudget())
	defer budget.Stop()
	for {
		stopped, err := o.StopRunAt(ctx, location)
		if stopped || (err != nil && !errors.Is(err, errStopProbeUnknown)) {
			return stopped, err
		}
		select {
		case <-ctx.Done():
			return false, err
		case <-budget.C:
			return false, err
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (o *Orchestrator) legacyRunStoppedOnce(ctx context.Context, location RunLocation, execID string) (bool, int, error) {
	if execID == "" {
		return false, 0, errors.New("cancelled execution has no inspectable ID")
	}
	stopped, err := o.StopRunAt(ctx, location)
	if err != nil || !stopped {
		return false, 0, err
	}
	running, code, err := o.container.ExecInspect(ctx, execID)
	if cerrdefs.IsNotFound(err) && o.runIsRecorded(location.RunID) {
		// The runtime has dropped the exec's record. The CLI's recorded process
		// is proven gone; only its exit code is lost.
		return true, -1, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("inspect cancelled execution: %w", err)
	}
	return !running, code, nil
}

// Protected capture owns the underlying process tree and its final result.
// Stopping an observer or seeing the wrapper exit cannot substitute for that
// exact retained terminal record. byPerson is a stop that alone ends the run.
// Otherwise the capture may have been ending it as well: at the run's limit it
// closes the output first, and so records an output error.
func (o *Orchestrator) confirmProtectedRunStop(ctx context.Context, location RunLocation, run RunState, byPerson bool) (runoutput.Snapshot, error) {
	// Each attempt runs several commands in the container, so they get rarer.
	pause := 100 * time.Millisecond
	var lastErr error
	for {
		stopped, err := o.StopRunAt(ctx, location)
		lastErr = err
		if stopped {
			snapshot, readErr := o.ReadRetainedRunResult(ctx, run)
			if readErr == nil && snapshot.Complete && (snapshot.Result.Reason == "exited" ||
				((snapshot.Result.Reason == "execution_cancelled" || !byPerson && providerStoppedReason(snapshot.Result.Reason)) && o.forcedHostEndConfirmed(ctx, run, snapshot))) {
				// CaptureHost labels requested nonzero stops execution_cancelled.
				// Accept that result only with its exact whole-tree stop proof,
				// as recovery already requires; a killed leader alone is insufficient.
				return snapshot, nil
			}
		}
		select {
		case <-ctx.Done():
			return runoutput.Snapshot{}, errors.Join(ctx.Err(), lastErr)
		case <-time.After(pause):
			if pause *= 2; pause > 2*time.Second {
				pause = 2 * time.Second
			}
		}
	}
}
