package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/crewship-ai/crewship/internal/provider"
)

// ErrEarlierRunsUnreadable refuses every run while nobody can tell which agents
// an earlier server had asked the runtime to start.
var ErrEarlierRunsUnreadable = errors.New("the records of earlier runs cannot be read")

// recoveredStarts holds the agents whose start an earlier server had asked for
// without learning the answer. The hold of such a start lives in memory, so a
// restart loses it, and the work that carried it may have been closed by a
// person meanwhile. The process can still appear, whatever was decided about
// the work, so the records of the runs are what keeps the agent.
type recoveredStarts struct {
	mu     sync.Mutex
	loaded bool
	runs   map[string]heldStart // by the key of the record; what a lost record no longer says
}

type heldStart struct {
	RunState
	key     string
	damaged bool // it does not say reliably where the process would be found
}

// loadRecoveredStarts reads the records once, before this server admits its
// first run: every start without an answer is then one of an earlier server.
// While the records cannot be read nobody is admitted, and the next run tries it
// again. A damaged record that still names its agent keeps only that agent.
func (o *Orchestrator) loadRecoveredStarts(ctx context.Context) error {
	r := &o.recoveredStarts
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loaded || o.state == nil {
		return nil
	}
	records, err := o.state.List(ctx, "agent_runs")
	if err != nil {
		return fmt.Errorf("%w: %w", ErrEarlierRunsUnreadable, err)
	}
	r.runs = map[string]heldStart{}
	for key, raw := range records {
		var run RunState
		broken := false
		if err := json.Unmarshal(raw, &run); err != nil {
			broken = true
			damaged, readable := damagedStart(key, raw)
			if !readable {
				o.logger.Error("the record of a run is damaged and does not say whose it is; no agent is started until it can be read", "run_id", key, "error", err)
				return fmt.Errorf("%w: run %s: %w", ErrEarlierRunsUnreadable, key, err)
			}
			o.logger.Error("the record of a run is damaged; what is left of it decides whether its agent is kept", "agent_id", damaged.AgentID, "run_id", key, "error", err)
			run = damaged
		}
		broken = broken || run.ID != key
		if startUnanswered(run) {
			if run.AgentID == "" {
				o.logger.Error("a run whose start is not confirmed does not say whose it is; no agent is started until its record does", "run_id", key)
				return fmt.Errorf("%w: run %s names no agent", ErrEarlierRunsUnreadable, key)
			}
			r.runs[key] = heldStart{RunState: run, key: key, damaged: broken}
			o.logger.Warn("the start of an agent is still not confirmed after the restart; keeping the agent until the runtime answers", "agent_id", run.AgentID, "run_id", key)
		}
	}
	r.loaded = true
	return nil
}

// damagedStart reads what is left of a damaged record, field by field. A field
// that cannot be read never speaks for letting the agent go.
func damagedStart(key string, raw []byte) (RunState, bool) {
	run := RunState{ID: key, AgentID: RuntimeRecordAgent(raw), Status: "running"}
	var fields map[string]json.RawMessage
	if run.AgentID == "" || json.Unmarshal(raw, &fields) != nil {
		return run, false
	}
	_ = json.Unmarshal(fields["container_id"], &run.ContainerID)
	var status string
	if json.Unmarshal(fields["status"], &status) == nil && status != "" {
		run.Status = status
	}
	if start, asked := fields["starting_exec_id"]; asked && json.Unmarshal(start, &run.StartingExecID) != nil {
		run.StartingExecID = unreadableExec
	}
	return run, true
}

// DamagedRun is what a damaged record leaves of a run nobody works on any more.
// It counts as over, unless its agent may still start: then it stays running,
// which keeps the agent reserved. A record that does not say so is taken for such.
func DamagedRun(key string, raw []byte) RunState {
	run, readable := damagedStart(key, raw)
	if !readable {
		run.StartingExecID = unreadableExec
	}
	run.Status = "running"
	if !startUnanswered(run) {
		run.Status = "error"
	}
	return run
}

// unreadableExec stands for a process the runtime cannot be asked about.
const unreadableExec = "?"

func startUnanswered(run RunState) bool {
	return run.StartingExecID != "" && !run.StartReleased && !endedStatus(run.Status)
}

// endedStatus knows the states a run ends in. Any other one, also none, is not
// an end.
func endedStatus(status string) bool {
	switch status {
	case "completed", "error", "failed", "cancelled", "stopped":
		return true
	}
	return false
}

// AgentStartHeld lets dispatch defer a planned attempt without spending a
// retry. Only the recovery loop and detached watcher need to probe the runtime.
// A negative answer is advisory: RunAgent still checks admission at launch.
func (o *Orchestrator) AgentStartHeld(ctx context.Context, agentID string) (bool, error) {
	if _, held := o.detachedHoldRunID(agentID); held {
		return true, nil
	}
	if err := o.loadRecoveredStarts(ctx); err != nil {
		return false, err
	}
	for _, run := range o.heldRecoveredStarts() {
		if run.AgentID == agentID {
			return true, nil
		}
	}
	return false, nil
}

// admitAfterRecoveredStarts refuses a run of an agent whose earlier process may
// still appear. The refusal proves that this run started nothing, so its work
// may wait and try again.
func (o *Orchestrator) admitAfterRecoveredStarts(ctx context.Context, agentID string) error {
	if err := o.loadRecoveredStarts(ctx); err != nil {
		return errors.Join(provider.ErrExecNotStarted, err)
	}
	for _, run := range o.heldRecoveredStarts() {
		if run.AgentID == agentID && !o.releaseRecoveredStart(ctx, run) {
			return errors.Join(fmt.Errorf("%w: run %s may still start", ErrAgentDetachedBusy, run.ID), provider.ErrExecNotStarted)
		}
	}
	return nil
}

// ReleaseRecoveredStarts looks once at every start held since the restart and
// lets go of those that are certainly over.
func (o *Orchestrator) ReleaseRecoveredStarts(ctx context.Context) {
	if err := o.loadRecoveredStarts(ctx); err != nil {
		o.logger.Warn("unanswered starts could not be looked at", "error", err)
		return
	}
	for _, run := range o.heldRecoveredStarts() {
		o.releaseRecoveredStart(ctx, run)
	}
}

func (o *Orchestrator) heldRecoveredStarts() []heldStart {
	o.recoveredStarts.mu.Lock()
	defer o.recoveredStarts.mu.Unlock()
	held := make([]heldStart, 0, len(o.recoveredStarts.runs))
	for _, run := range o.recoveredStarts.runs {
		held = append(held, run)
	}
	return held
}

func (o *Orchestrator) releaseRecoveredStart(ctx context.Context, run heldStart) bool {
	ctx, cancel := context.WithTimeout(ctx, preflightExecTimeout)
	defer cancel()
	if !o.recoveredStartOver(ctx, run) {
		return false
	}
	// The proof may not be there again: the same container can be started once
	// more. The name of the process stays, a stop that is still going on needs it
	// to be told as one without a result.
	stored, ended := false, false
	if err := o.updateStart(run.key, func(r *RunState) {
		ended = endedStatus(r.Status)
		if !ended && r.StartingExecID == run.StartingExecID && !r.StartReleased {
			r.StartRuledOut, r.StartReleased, stored = true, true, true
		}
	}); unreadableRecord(err) {
		// No later try can store it either. A restart holds the agent again.
		o.logger.Warn("an unconfirmed start can no longer happen, but its damaged record cannot take the proof; a restart will reserve the agent again", "agent_id", run.AgentID, "run_id", run.ID, "error", err)
		ended = true // told already
	} else if err != nil {
		o.logger.Warn("the proof that an earlier start is over could not be stored; the agent stays reserved and it is tried again", "agent_id", run.AgentID, "run_id", run.ID, "error", err)
		return false
	}
	o.recoveredStarts.mu.Lock()
	_, held := o.recoveredStarts.runs[run.key]
	delete(o.recoveredStarts.runs, run.key)
	other := ""
	for _, left := range o.recoveredStarts.runs {
		if left.AgentID == run.AgentID {
			other = left.ID
		}
	}
	o.recoveredStarts.mu.Unlock()
	if detached, found := o.detachedHoldRunID(run.AgentID); found && other == "" {
		other = detached
	}
	// An administrator waits for the first of these lines; the upgrade guide
	// quotes it.
	switch {
	case stored && other == "":
		o.logger.Info("agent released: its unconfirmed start can no longer happen", "agent_id", run.AgentID, "run_id", run.ID)
	case stored:
		o.logger.Info("an unconfirmed start can no longer happen; the agent stays reserved for another run", "agent_id", run.AgentID, "run_id", run.ID, "reserved_for", other)
	case held && !ended:
		o.logger.Warn("an unconfirmed start can no longer happen, but its record did not take the proof", "agent_id", run.AgentID, "run_id", run.ID)
	}
	return true
}

func unreadableRecord(err error) bool {
	var syntax *json.SyntaxError
	var field *json.UnmarshalTypeError
	return errors.As(err, &syntax) || errors.As(err, &field)
}

// recoveredStartOver reports whether the process of the run is gone and cannot
// appear any more. Whatever it cannot find out keeps the agent. A record that
// was lost or damaged meanwhile proves nothing: the run held in memory still
// says what to look for.
func (o *Orchestrator) recoveredStartOver(ctx context.Context, run heldStart) bool {
	raw, err := o.state.Get(ctx, "agent_runs", run.key)
	if err != nil {
		return false
	}
	var current RunState
	if len(raw) > 0 && json.Unmarshal(raw, &current) == nil && current.ID == run.ID && current.AgentID == run.AgentID && endedStatus(current.Status) {
		return true // its end was proven and recorded elsewhere
	}
	if run.ContainerID == "" {
		return false
	}
	if absent, err := o.containerRuntimeAbsent(ctx, run.ContainerID); err == nil && absent {
		return true
	}
	if run.damaged {
		return false
	}
	if !run.StartRuledOut {
		settler, ok := o.container.(provider.ExecSettler)
		if !ok || settler.SettleExec(ctx, run.ContainerID, run.StartingExecID) != nil {
			return false
		}
	}
	// It may have started before the runtime ruled that out.
	alive, err := o.runIsAliveAt(ctx, RunLocation{ContainerID: run.ContainerID, AgentSlug: run.AgentSlug, RunID: run.ID, Managed: run.ManagedLaunch != nil})
	return err == nil && !alive
}

// startAnswered reports whether the start of the run was settled already. It is
// asked before a look for the process: a look from before the answer can have
// missed a process that appeared in between.
func (o *Orchestrator) startAnswered(ctx context.Context, location RunLocation) bool {
	if _, unknown := o.unknownStarts.Load(location.RunID); unknown {
		return false
	}
	if _, owned := o.agentRuns.Load(location.RunID); owned || o.state == nil {
		return true
	}
	raw, err := o.state.Get(ctx, "agent_runs", location.RunID)
	if err != nil {
		return false
	}
	var run RunState
	return len(raw) == 0 || json.Unmarshal(raw, &run) != nil || run.StartingExecID == "" || run.StartRuledOut || run.ContainerID != location.ContainerID
}

// absenceCounts is startRuledOut for a look that found no process.
func (o *Orchestrator) absenceCounts(ctx context.Context, location RunLocation, answered bool) error {
	if err := o.startRuledOut(ctx, location); err != nil || answered {
		return err
	}
	if absent, err := o.containerRuntimeAbsent(ctx, location.ContainerID); err == nil && absent {
		return nil
	}
	return fmt.Errorf("run %s: %w", location.RunID, errStartNotRuledOut)
}
