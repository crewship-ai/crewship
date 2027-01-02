package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// ErrAgentStopped identifies a SIGTERM exit following an explicit agent stop.
// It does not turn an unrelated failure or a successful late completion into
// cancellation, and is never used as proof that a process has stopped.
var ErrAgentStopped = errors.New("agent stopped by user")

var ErrRunAlreadyOwned = errors.New("run identity already owned")

// AgentStopOutcome is the success half of StopAgentOutcome (#2879).
type AgentStopOutcome string

const (
	// AgentStopStopped: at least one invocation existed and its absence is
	// now confirmed.
	AgentStopStopped AgentStopOutcome = "stopped"
	// AgentStopCommandMayFinish: so it is, but a command it had started could
	// not be ended and may still finish.
	AgentStopCommandMayFinish AgentStopOutcome = "stopped_command_may_finish"
	// AgentStopAlreadyStopped: nothing was running, positively established
	// (see StopAgentOutcome); the stop is idempotent.
	AgentStopAlreadyStopped AgentStopOutcome = "already_stopped"
)

// The two refusal classes of StopAgentOutcome, so callers map refusals to
// stable codes without matching messages. A refusal wraps ErrStopNotConfirmed
// whenever any failure may hide a live process; only a refusal made purely of
// unreadable runtime evidence is ErrRuntimeUnavailable alone. Check
// ErrStopNotConfirmed first.
var (
	// ErrStopNotConfirmed: a process of this agent exists or may exist (a
	// live run this process does not own, a legacy record without a runtime
	// location, an unrecognised non-terminal record) and its absence could
	// not be confirmed.
	ErrStopNotConfirmed = errors.New("stop not confirmed")
	// ErrRuntimeUnavailable: the evidence needed to decide could not be read
	// at all — no state store, an unreadable run list, or a container runtime
	// that does not answer inspection.
	ErrRuntimeUnavailable = errors.New("runtime unavailable")
)

// Stable refusal codes for the stop routes, one per refusal class. The
// daemon's POST /agents/{id}/stop sends them and the public route forwards
// them unchanged, so CLI and web branch on these, never on sentences.
const (
	AgentStopCodeNotConfirmed       = "stop_not_confirmed"
	AgentStopCodeRuntimeUnavailable = "runtime_unavailable"
	// The agent goes on working: the container's rules refused the signal, or
	// no way to end this agent on this runtime is verified.
	AgentStopCodeRefused     = "stop_refused"
	AgentStopCodeUnsupported = "stop_unsupported"
)

// terminalRunStatus lists the agent_runs statuses that name a finished run.
// Any other status, including one this build does not know, may be live.
func terminalRunStatus(status string) bool {
	switch status {
	case "completed", "error", "failed", "cancelled", "stopped":
		return true
	}
	return false
}

func (o *Orchestrator) agentStopRequested(runID string) bool {
	v, ok := o.agentRuns.Load(runID)
	if !ok {
		return false
	}
	c := v.(*agentRunControl)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped
}

// agentRunControl is process-local ownership of a RunAgent invocation. Stop
// closes its creation gate before signalling; disconnecting a stream alone is
// never reported as a stopped process.
type agentRunControl struct {
	mu                sync.Mutex
	agentID           string
	workspaceID       string
	crewID            string
	location          RunLocation
	cancel            context.CancelFunc
	stopped, creating bool
	handedOver        bool          // cancelled to end its own run through the runtime
	gone              chan struct{} // closed once a stop has proven the end of the process
	goneOnce          sync.Once
	done              chan struct{}
}

func (o *Orchestrator) trackAgentRun(ctx context.Context, req *AgentRunRequest) (context.Context, func(), error) {
	caller := ctx
	ctx, cancel := context.WithCancel(ctx)
	c := &agentRunControl{agentID: req.AgentID, workspaceID: req.WorkspaceID, crewID: req.CrewID, location: RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID, Managed: o.managedLaunchCrews[req.CrewID]}, cancel: cancel, gone: make(chan struct{}), done: make(chan struct{})}
	o.runRecoveryMu.Lock()
	if req.DurableOutputDir != "" || req.HostOutputDir != "" {
		raw, err := o.state.Get(ctx, "agent_runs", req.RunID)
		if err != nil || len(raw) != 0 {
			o.runRecoveryMu.Unlock()
			cancel()
			if err != nil {
				return ctx, nil, fmt.Errorf("read durable execution identity: %w", err)
			}
			return ctx, nil, fmt.Errorf("%w: %s", ErrRunAlreadyOwned, req.RunID)
		}
	}
	_, loaded := o.agentRuns.LoadOrStore(req.RunID, c)
	o.runRecoveryMu.Unlock()
	o.runHomeSweep.note(req.ContainerID)
	if loaded {
		cancel()
		return ctx, nil, fmt.Errorf("%w: %s", ErrRunAlreadyOwned, req.RunID)
	}
	forgetCaller := o.noteStopRequest(caller, req.RunID)
	prior := req.ExecGate
	live := o.agentLiveness()
	agentID := req.AgentID
	req.ExecGate = func(ctx context.Context) error {
		c.mu.Lock()
		stopped := c.stopped
		c.mu.Unlock()
		if stopped {
			return context.Canceled
		}
		if live != nil && agentID != "" {
			if err := live(ctx, agentID); err != nil {
				return err
			}
		}
		// A caller's durable gate can block on storage. Never hold the stop
		// mutex across it: a stop must be able to cancel preparation.
		if prior != nil {
			if err := prior(ctx); err != nil {
				return err
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.stopped {
			return context.Canceled
		}
		c.creating = true
		return nil
	}

	return ctx, func() {
		forgetCaller()
		cancel()
		c.mu.Lock()
		neverCreated := c.stopped && !c.creating
		c.mu.Unlock()
		if neverCreated {
			o.noteRunGone(req.RunID)
		}
		close(c.done)
		o.runRecoveryMu.Lock()
		o.agentRuns.CompareAndDelete(req.RunID, c)
		o.runRecoveryMu.Unlock()
	}, nil
}

// StopAgent is StopAgentOutcome without the outcome: nil means the agent is
// confirmed not running, either stopped now or already idle.
func (o *Orchestrator) StopAgent(ctx context.Context, agentID string) error {
	_, err := o.StopAgentOutcome(ctx, agentID)
	return err
}

// StopAgentOutcome stops current invocations and durable running records
// recovered after a server restart. New submissions remain a separate
// admission decision. It waits for both runtime absence and RunAgent
// settlement; an unresponsive provider or creation that outlives the deadline
// is a refusal, not STOPPED.
//
// AgentStopAlreadyStopped is returned only when all of these hold (#2879):
// this process owns no invocation of the agent (in-process ownership covers
// the window before the durable running write); the agent_runs store exists
// and lists without error; every record decodes or names another agent; and
// none of this agent's records has a non-terminal status. A running record
// is restart ownership: it is stopped at its persisted container/session
// location and yields AgentStopStopped once the runtime confirms absence.
// Every refusal wraps ErrStopNotConfirmed or ErrRuntimeUnavailable (see there).
func (o *Orchestrator) StopAgentOutcome(ctx context.Context, agentID string) (AgentStopOutcome, error) {
	var runs []*agentRunControl
	o.agentRuns.Range(func(_, v any) bool {
		c := v.(*agentRunControl)
		if c.agentID == agentID {
			runs = append(runs, c)
		}
		return true
	})
	// Close every gate before cancelling preparation (which can wake callers).
	creating := make([]bool, len(runs))
	for i, c := range runs {
		c.mu.Lock()
		c.stopped = true
		creating[i] = c.creating
		c.mu.Unlock()
	}
	// The request is durable before anything ends because of it.
	var recorded sync.WaitGroup
	for i, c := range runs {
		recorded.Go(func() {
			if creating[i] {
				o.recordStopRequest(c.location.RunID, "agent_stop")
			}
			o.stopRequests.request(c.location.RunID)
		})
	}
	recorded.Wait()
	for i, c := range runs {
		if !creating[i] {
			c.cancel()
		}
	}
	// Ownership inspection may block or fail. Known invocations still receive
	// their stop independently, and one slow provider cannot starve its siblings.
	stopResults := make(chan error, len(runs))
	for i, c := range runs {
		go func() { stopResults <- o.stopAgentInvocation(ctx, c, creating[i]) }()
	}
	var errs []error
	var recovered []RunState
	var lateOwners []*agentRunControl
	if o.state == nil {
		// Without durable ownership a run surviving a restart is invisible.
		// Owned invocations are still stopped; idleness cannot be established.
		if len(runs) == 0 {
			errs = append(errs, fmt.Errorf("%w: no runtime ownership store", ErrRuntimeUnavailable))
		}
	} else {
		states, err := o.state.List(ctx, "agent_runs")
		if err != nil {
			errs = append(errs, fmt.Errorf("%w: inspect runtime ownership: %w", ErrRuntimeUnavailable, err))
		}
		for _, raw := range states {
			var state RunState
			if err := json.Unmarshal(raw, &state); err != nil {
				// A corrupt record that still names another agent says
				// nothing about this one.
				if owner := RuntimeRecordAgent(raw); owner != "" && owner != agentID {
					continue
				}
				errs = append(errs, fmt.Errorf("%w: decode runtime ownership: %w", ErrStopNotConfirmed, err))
				continue
			}
			if state.AgentID != agentID || terminalRunStatus(state.Status) {
				continue
			}
			if state.Status != "running" {
				errs = append(errs, fmt.Errorf("%w: run %s has unrecognised status %q", ErrStopNotConfirmed, state.ID, state.Status))
				continue
			}
			owned := false
			for _, c := range runs {
				if c.location.RunID == state.ID {
					owned = true
					break
				}
			}
			if !owned {
				// Tracking precedes the durable running write. A control can
				// therefore appear after our initial snapshot, but before List.
				if v, ok := o.agentRuns.Load(state.ID); ok {
					c := v.(*agentRunControl)
					if c.agentID != agentID {
						errs = append(errs, fmt.Errorf("run ownership changed for %s", state.ID))
						continue
					}
					lateOwners = append(lateOwners, c)
				} else {
					recovered = append(recovered, state)
				}
			}
		}
	}
	lateResults := make(chan error, len(lateOwners))
	for _, c := range lateOwners {
		c.mu.Lock()
		c.stopped = true
		creating := c.creating
		c.mu.Unlock()
		if creating {
			o.recordStopRequest(c.location.RunID, "agent_stop")
		}
		o.stopRequests.request(c.location.RunID)
		if !creating {
			c.cancel()
		}
		go func() { lateResults <- o.stopAgentInvocation(ctx, c, creating) }()
	}
	if len(recovered) > 0 && o.container == nil {
		errs = append(errs, fmt.Errorf("%w: no container provider to stop %d recovered run(s)", ErrRuntimeUnavailable, len(recovered)))
		recovered = nil
	}
	recoveredResults := make(chan error, len(recovered))
	for _, state := range recovered {
		go func() { recoveredResults <- o.stopRecoveredAgentRun(ctx, state) }()
	}

	for range runs {
		if err := <-stopResults; err != nil {
			errs = append(errs, err)
		}
	}
	for range lateOwners {
		if err := <-lateResults; err != nil {
			errs = append(errs, err)
		}
	}
	for range recovered {
		if err := <-recoveredResults; err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return "", classifyStopRefusal(errs)
	}
	if len(runs) == 0 && len(lateOwners) == 0 && len(recovered) == 0 {
		return AgentStopAlreadyStopped, nil
	}
	deadline := routineDeadline(ctx)
	for _, c := range append(runs, lateOwners...) {
		o.awaitStoppedRoutinesUntil(c.location.RunID, deadline)
		if o.StopLeftCommands(c.location.RunID) {
			return AgentStopCommandMayFinish, nil
		}
	}
	for _, state := range recovered {
		if o.StopLeftCommands(state.ID) {
			return AgentStopCommandMayFinish, nil
		}
	}
	return AgentStopStopped, nil
}

// classifyStopRefusal reports ErrRuntimeUnavailable only when every failure
// was an unreadable runtime; any other failure means a process may be live.
func classifyStopRefusal(errs []error) error {
	joined := errors.Join(errs...)
	for _, err := range errs {
		if errors.Is(err, ErrRuntimeUnavailable) {
			continue
		}
		if errors.Is(err, ErrStopNotConfirmed) {
			return joined
		}
		return fmt.Errorf("%w: %w", ErrStopNotConfirmed, joined)
	}
	return joined
}

// A server restart loses the invocation but not its durable runtime identity.
// Signal only that exact location, and persist cancellation only after the
// provider confirms absence. Missing legacy identities remain unconfirmed.
func (o *Orchestrator) stopRecoveredAgentRun(ctx context.Context, state RunState) error {
	err := o.stopRecoveredRun(ctx, state, "agent_stop")
	if errors.Is(err, ErrRunEndedUnstopped) {
		return nil // not running either way; its record says that no stop ended it
	}
	return err
}

func (o *Orchestrator) stopAgentInvocation(ctx context.Context, c *agentRunControl, creating bool) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var last error
	handedOver := false
	for {
		done := false
		select {
		case <-c.done:
			done = true
		default:
		}
		if !creating && done {
			return nil
		}
		select {
		case <-c.gone:
			// The agent has ended. What is left is bookkeeping and routines it
			// had started, and those must not turn this into a failure.
			wait := time.NewTimer(time.Until(routineDeadline(ctx)))
			defer wait.Stop()
			select {
			case <-c.done:
			case <-wait.C:
			}
			return nil
		default:
		}
		// While the invocation ends its own run through the runtime, nothing
		// else gets into the container.
		if creating && (!handedOver || done) {
			stopped, err := o.StopRunAt(ctx, c.location)
			last = err
			if err == nil && stopped && done {
				return nil
			}
			if errors.Is(err, ErrStopRefused) {
				if done {
					if o.RunStopState(c.location.RunID) == StopStateUnsupported {
						err = errors.Join(ErrStopUnsupported, err)
					}
					return err
				}
				// Only the invocation knows its exec. Cancelled, it takes the
				// same way as the stop of a chat.
				handedOver = true
				c.handOver()
				// That refusal is history now: the runtime may be ending the
				// agent this moment, so nobody can say that it goes on.
				last = nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stop run %s not confirmed: %w", c.location.RunID, errors.Join(ctx.Err(), last))
		case <-tick.C:
		}
	}
}

// handOver lets the invocation end its own run through the runtime. Only it
// knows the exec, and until it returns nothing else gets into the container.
func (c *agentRunControl) handOver() {
	c.mu.Lock()
	c.handedOver = true
	c.mu.Unlock()
	c.cancel()
}

// RunProvenGone reports that the run's process has provably ended, or that it
// never had one.
func (o *Orchestrator) RunProvenGone(runID string) bool {
	o.stopRequests.mu.Lock()
	defer o.stopRequests.mu.Unlock()
	r := o.stopRequests.runs[runID]
	return r != nil && r.gone
}

// noteRunGone tells a waiting agent stop that the process is proven gone.
func (o *Orchestrator) noteRunGone(runID string) {
	o.stopRequests.mu.Lock()
	o.stopRequests.entry(runID).gone = true
	o.stopRequests.mu.Unlock()
	if v, ok := o.agentRuns.Load(runID); ok {
		c := v.(*agentRunControl)
		c.goneOnce.Do(func() { close(c.gone) })
	}
}

// persistStoppedRun acknowledges cancellation only when its durable state write
// succeeds. Both explicit stops and deleted-agent cleanup retain retry evidence
// if storage is unavailable after the provider has confirmed runtime absence.
func (o *Orchestrator) persistStoppedRun(ctx context.Context, state RunState) error {
	return o.persistStoppedRunWithOrigin(ctx, state, "agent_stop")
}

func (o *Orchestrator) persistStoppedRunWithOrigin(ctx context.Context, state RunState, origin string) error {
	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return fmt.Errorf("state provider cannot atomically persist stopped run")
	}
	return atomic.Update(ctx, "agent_runs", state.ID, func(raw []byte) ([]byte, error) {
		// A concurrent cleanup may already have removed this identity.
		// Preserve absence rather than recreating the row or reporting failure.
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, fmt.Errorf("decode stopped run %s: %w", state.ID, err)
		}
		// A concurrent terminal writer retains its outcome. Only the still
		// running record can transition to confirmed cancellation.
		if current.Status != "running" {
			return raw, nil
		}
		if _, owned := o.agentRuns.Load(state.ID); !owned {
			current.StopJournalPending = true
			current.StopOrigin = origin
			current.CommandMayFinish = o.StopLeftCommands(state.ID)
		}
		current.Status, current.LastActivity = "cancelled", time.Now()
		return json.Marshal(current)
	})
}

// RuntimeRecordAgent recovers only the ownership field when another field is
// malformed. Invalid JSON or missing ownership cannot be safely scoped.
func RuntimeRecordAgent(raw []byte) string {
	var owner struct {
		AgentID string `json:"agent_id"`
	}
	if json.Unmarshal(raw, &owner) != nil {
		return ""
	}
	return owner.AgentID
}
