package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A run whose creation was admitted can still end without a process, and its
// start can be cut off so that nobody knows. The two must never be mixed up:
// the first ends the run at once, the second keeps the agent until the runtime
// has answered.

// NothingStarted reports that err proves that the run never had a process:
// its creation was refused, or the runtime was not asked to start it.
func NothingStarted(err error) bool {
	return errors.Is(err, ErrExecRefused) || errors.Is(err, provider.ErrExecNotStarted)
}

// endUnstartedRun settles a run whose process was provably never started. A
// person who stopped it meanwhile gets a confirmed stop, not a failure.
func (o *Orchestrator) endUnstartedRun(ctx context.Context, req AgentRunRequest, runID string, journalCmd journalCmdView, startedAt time.Time, cause error) error {
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), preflightExecTimeout)
	defer cancel()
	byChat, byAgent := o.explicitStopCaused(ctx, req.RunID), o.agentStopRequested(req.RunID)
	status, severity, summary := "error", "error", fmt.Sprintf("%s was not started: %v", req.AgentSlug, privateRunError(req, cause))
	fields := map[string]any{"error": privateRunError(req, cause).Error(), "not_started": true, "duration_ms": time.Since(startedAt).Milliseconds()}
	if byChat || byAgent || errors.Is(ctx.Err(), context.Canceled) {
		status, severity, summary = "cancelled", "warn", fmt.Sprintf("%s: ended before it was started", req.AgentSlug)
		fields["cancelled"] = true
	}
	o.loggerForRun(req).Warn("no agent process was started", "agent_id", req.AgentID, "run_id", req.RunID, "status", status, "error", privateRunError(req, cause))
	o.failRun(cleanCtx, req, runID, status)
	_, _ = o.journalForRun(req).Emit(cleanCtx, JournalEntry{
		WorkspaceID: req.WorkspaceID, CrewID: req.CrewID, AgentID: req.AgentID, MissionID: req.MissionID,
		Type: "exec.command", Severity: severity, ActorType: "agent", ActorID: req.AgentID,
		Summary: summary, Payload: execCommandPayload(req, journalCmd, "end", fields),
	})
	o.markAgentOnline(cleanCtx, req, map[string]any{"reason": "exec_not_started"})
	o.noteRunGone(req.RunID)
	if req.strictContentPrivacy {
		return errors.Join(ErrPrivateRunUnqualified, provider.ErrExecNotStarted)
	}
	err := fmt.Errorf("exec agent: %w", cause)
	switch {
	case byChat:
		o.awaitStoppedRoutines(req.RunID)
		return errors.Join(context.Canceled, ErrExecutionStopConfirmed, err)
	case byAgent:
		return errors.Join(context.Canceled, err)
	}
	return err
}

// holdUnknownStart keeps the agent, its place and its credentials while nobody
// knows whether its process runs. The hold frees them once the runtime has
// ruled out both a running process and a late start, or the container is gone.
func (o *Orchestrator) holdUnknownStart(ctx context.Context, req AgentRunRequest, hold *detachedHold, cause error) error {
	o.unknownStarts.Store(req.RunID, struct{}{})
	if errors.Is(context.Cause(ctx), ws.ErrExplicitStopRequested) || !ws.StopRequested(ctx) && o.agentStopRequested(req.RunID) {
		o.noteStopState(req.RunID, StopStateUnconfirmed)
	}
	o.loggerForRun(req).Error("the start of the agent is not confirmed; keeping the agent until the runtime answers", "agent_id", req.AgentID, "run_id", req.RunID, "error", privateRunError(req, cause))
	if err := o.registerDetachedHold(hold, o.detachedPollInterval); err != nil {
		o.loggerForRun(req).Error("hold of an unknown start failed; retaining ownership", "run_id", req.RunID, "error", err)
	}
	return fmt.Errorf("%w: %w", ErrDetachedStillRunning, cause)
}

func (h *detachedHold) location() RunLocation {
	return RunLocation{ContainerID: h.containerID, AgentSlug: h.agentSlug, RunID: h.runID, Managed: h.req.managedLaunch != nil}
}

// unknownStartEnded stops what the start may have left and reports whether the
// run is certainly over. Finding no process is not enough: the start may still
// be on its way, and only the runtime can rule that out.
func (o *Orchestrator) unknownStartEnded(ctx context.Context, h *detachedHold) (bool, error) {
	location := h.location()
	stopped, err := o.stopRunAt(ctx, location)
	if err != nil || !stopped {
		return false, err
	}
	if h.settled {
		o.admitLeftovers(ctx, location)
		return true, nil
	}
	settler, ok := o.container.(provider.ExecSettler)
	if !ok {
		return false, errors.New("this container runtime cannot rule out a late start")
	}
	if err := settler.SettleExec(ctx, h.containerID, h.execID); err != nil {
		return false, err
	}
	// It may have started after the first look and left something behind.
	h.settled = true
	if stopped, err = o.stopRunAt(ctx, location); err != nil || !stopped {
		return false, err
	}
	o.admitLeftovers(ctx, location)
	return true, nil
}

// errStartNotRuledOut says that no process was found, but one may still appear.
var errStartNotRuledOut = fmt.Errorf("%w: its start is not ruled out", ErrStopNotConfirmed)

// startRuledOut refuses to call a run over while its process may still appear.
// The hold of that start lifts this, or a container that is gone. For the run of
// an earlier server, which has no hold, the runtime is asked here; a start it
// rules out is recorded, and the next look for the process then decides.
func (o *Orchestrator) startRuledOut(ctx context.Context, location RunLocation) error {
	_, unknown := o.unknownStarts.Load(location.RunID)
	execID := ""
	if !unknown {
		if _, owned := o.agentRuns.Load(location.RunID); owned || o.state == nil {
			return nil // RunAgent has the answer of this start, or still waits for it
		}
		raw, err := o.state.Get(ctx, "agent_runs", location.RunID)
		if err != nil {
			return fmt.Errorf("run %s: %w: %w", location.RunID, errStartNotRuledOut, err)
		}
		var run RunState
		if len(raw) == 0 || json.Unmarshal(raw, &run) != nil || run.StartingExecID == "" || run.StartRuledOut || run.ContainerID != location.ContainerID {
			return nil
		}
		execID = run.StartingExecID
	}
	if absent, err := o.containerRuntimeAbsent(ctx, location.ContainerID); err == nil && absent {
		return nil
	}
	if settler, ok := o.container.(provider.ExecSettler); ok && execID != "" && settler.SettleExec(ctx, location.ContainerID, execID) == nil {
		if err := o.updateStart(location.RunID, func(r *RunState) {
			r.StartRuledOut = r.StartingExecID == execID
		}); err != nil {
			return fmt.Errorf("run %s: %w: %w", location.RunID, errStartNotRuledOut, err)
		}
	}
	return fmt.Errorf("run %s: %w", location.RunID, errStartNotRuledOut)
}

// noteStarting records, before the runtime is asked to start it, which process
// the run is about to get. Without that record a server that takes over after a
// crash would take the missing process for the end of the run. A record that
// could not be stored earlier is written now, and without one nothing starts.
func (o *Orchestrator) noteStarting(run RunState, execID string) error {
	if o.state == nil || execID == "" {
		return nil
	}
	change := func(raw []byte) ([]byte, error) {
		current := run
		if raw != nil {
			current = RunState{}
			if err := json.Unmarshal(raw, &current); err != nil {
				return nil, err
			}
			if current.ID != run.ID || current.ContainerID != run.ContainerID || current.Status != "running" {
				return nil, errors.New("the record belongs to another run or has ended")
			}
		}
		current.StartingExecID, current.StartRuledOut, current.StartReleased = execID, false, false
		return json.Marshal(current)
	}
	if err := o.changeRunRecord(run.ID, change); err != nil {
		return fmt.Errorf("the start of the agent could not be recorded: %w", err)
	}
	return nil
}

// noteStarted hands the process over to the run in the same write that lifts the
// mark. A mark that stays only makes a later server more careful.
func (o *Orchestrator) noteStarted(req AgentRunRequest, execID string) {
	if o.state == nil {
		return
	}
	if err := o.updateStart(req.RunID, func(r *RunState) {
		r.ExecID, r.StartingExecID, r.StartRuledOut, r.StartReleased = execID, "", false, false
	}); err != nil {
		o.loggerForRun(req).Warn("could not record that the agent has started", "run_id", req.RunID, "error", err)
	}
}

func (o *Orchestrator) updateStart(runID string, update func(*RunState)) error {
	return o.changeRunRecord(runID, func(raw []byte) ([]byte, error) {
		var current RunState
		if raw == nil {
			return nil, nil
		}
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if current.StartingExecID == "" {
			return raw, nil
		}
		update(&current)
		return json.Marshal(current)
	})
}

// changeRunRecord changes the record in one transaction, so that a stop stored
// meanwhile stays.
func (o *Orchestrator) changeRunRecord(runID string, change func([]byte) ([]byte, error)) error {
	ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
	defer cancel()
	if atomic, ok := o.state.(provider.AtomicStateProvider); ok {
		return atomic.Update(ctx, "agent_runs", runID, change)
	}
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		raw = nil
	}
	if raw, err = change(raw); err != nil || raw == nil {
		return err
	}
	return o.state.Set(ctx, "agent_runs", runID, raw)
}

// endUnknownStart is one look of the hold of such a start.
func (o *Orchestrator) endUnknownStart(h *detachedHold) bool {
	ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
	defer cancel()
	ended, err := o.unknownStartEnded(ctx, h)
	if err != nil || !ended {
		absent, absentErr := o.containerRuntimeAbsent(ctx, h.containerID)
		if absentErr != nil || !absent {
			return false
		}
	}
	// Without a person's stop the run failed: its result is not known.
	stopped, err := o.StopRecorded(ctx, h.runID)
	o.closeDetachedHoldAs(h, true, err == nil && stopped)
	o.unknownStarts.Delete(h.runID)
	o.noteRunGone(h.runID)
	return true
}
