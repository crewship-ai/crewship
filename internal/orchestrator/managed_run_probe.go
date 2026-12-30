package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
)

// RetainManagedRunLocation captures admitted mode while the creation gate still
// owns the invocation. Callers retain the result after RunAgent returns; current
// pilot selection is not evidence for an already admitted or recovered run.
// Legacy locations incur no durable state reads or container inspection.
func (o *Orchestrator) RetainManagedRunLocation(ctx context.Context, location RunLocation) (RunLocation, error) {
	if !o.knownManagedRunLocation(location) {
		return location, nil
	}
	return o.readManagedRunLocation(ctx, location, true)
}

func (o *Orchestrator) knownManagedRunLocation(location RunLocation) bool {
	known := location.Managed
	if value, ok := o.agentRuns.Load(location.RunID); ok {
		owner := value.(*agentRunControl)
		if owner.location.ContainerID == location.ContainerID && owner.location.AgentSlug == location.AgentSlug {
			known = known || owner.location.Managed
		}
	}
	// HOME-based StopRun/RunIsAlive callers can outlive agentRuns while a
	// detached hold retains their HOME. Its admitted request is authoritative
	// even if the current pilot selector no longer contains the crew.
	if !known {
		o.detachedMu.Lock()
		if hold := o.detached[location.RunID]; hold != nil && hold.containerID == location.ContainerID && hold.agentSlug == location.AgentSlug {
			known = hold.req.managedLaunch != nil
		}
		o.detachedMu.Unlock()
	}
	// Legacy callers do not read durable state or gain new refusal/inspect
	// behavior. Recovery callers carry the host-persisted Managed marker.
	return known
}

// managedRunProbeFromState shares the lifecycle probe's already loaded state
// with host-mode routing. A second read could change the launch mode between
// classification and signalling, or erase the original durable-read refusal.
func (o *Orchestrator) managedRunProbeFromState(location RunLocation, state RunState, stateErr error, stop bool) (string, error) {
	sig := ""
	if stop {
		sig = "TERM"
	}
	return o.managedRunProbeFromStateSignal(location, state, stateErr, sig, nil)
}

// managedRunProbeFromStateSignal is managedRunProbeFromState with the stop
// signal chosen by the caller ("" probes without signalling). known are the
// run's processes found by earlier stop attempts.
func (o *Orchestrator) managedRunProbeFromStateSignal(location RunLocation, state RunState, stateErr error, sig string, known []string) (string, error) {
	denied := errors.New("managed launch: durable run identity unavailable; runtime absence unconfirmed")
	if stateErr != nil {
		return "", denied
	}
	probe := managedDirectRunProbe(location.RunID, false)
	if sig != "" {
		probe = runTreeStopProbe(directRunPIDFile(location.RunID), agentHomeDir(location.AgentSlug, location.RunID), sig, known, state.ManagedLaunch != nil)
	}
	if state.ManagedLaunch == nil {
		if o.knownManagedRunLocation(location) {
			return "", denied
		}
		return probe, nil
	}
	if state.ID != location.RunID || state.ContainerID != location.ContainerID || state.AgentSlug != location.AgentSlug {
		return "", denied
	}
	return probe + "echo UNKNOWN; exit; ", nil
}

// Only legacy lifecycle probes opt into a durable read. Creation gates retain
// the existing admission behavior for crews outside the managed-launch pilot.
func (o *Orchestrator) readManagedRunLocation(ctx context.Context, location RunLocation, required bool) (RunLocation, error) {
	denied := errors.New("managed launch: durable run identity unavailable; runtime absence unconfirmed")
	if o.state == nil {
		if !required {
			return location, nil
		}
		return location, denied
	}
	raw, err := o.state.Get(ctx, "agent_runs", location.RunID)
	if err != nil {
		return location, denied
	}
	if len(raw) == 0 {
		if !required {
			return location, nil
		}
		return location, denied
	}
	var state RunState
	if json.Unmarshal(raw, &state) != nil {
		return location, denied
	}
	if state.ManagedLaunch == nil {
		if !required {
			return location, nil
		}
		return location, denied
	}
	if state.ID != location.RunID || state.ContainerID != location.ContainerID || state.AgentSlug != location.AgentSlug {
		return location, denied
	}
	location.Managed = true
	return location, nil
}

func (o *Orchestrator) managedRunProbe(ctx context.Context, location RunLocation, stop bool) (string, error) {
	retained, err := o.RetainManagedRunLocation(ctx, location)
	if err != nil {
		return "", err
	}
	if !retained.Managed {
		retained, err = o.readManagedRunLocation(ctx, location, false)
		if err != nil {
			return "", err
		}
		if !retained.Managed {
			return directRunProbe(location.RunID, stop), nil
		}
	}
	// A missing or unreadable PID file is UNKNOWN, never tmux ABSENT. A
	// positively inspected stopped/removed container can still prove absence.
	return managedDirectRunProbe(location.RunID, stop) + "echo UNKNOWN; exit; ", nil
}
