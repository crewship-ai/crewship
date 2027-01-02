package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// ErrAgentDetachedBusy is the admission refusal for an agent whose previous
// run returned ErrDetachedStillRunning with a stop that could not be
// confirmed (#2626). A process nobody has confirmed dead still occupies the
// agent's exclusivity and the host's capacity, so starting a second run for
// the same agent would be exactly the two-runtimes-for-one-agent shape the
// dispatcher's supersede rule exists to prevent. The refusal lifts itself
// when the hold's watcher confirms the runtime is gone.
var ErrAgentDetachedBusy = errors.New("orchestrator: agent busy: a previous run's detached exec is still alive")

// detachedHold is one agent's live-but-unsupervised exec: RunAgent has
// returned ErrDetachedStillRunning, the bounded stop inside that call could
// not confirm the process was gone, and somebody has to keep the truth until
// it is. What the hold owns:
//
//   - the departed run's run-slot release, so host capacity reflects a
//     process that may still be burning it;
//   - the agent's admission, via the map it lives in;
//   - the terminal bookkeeping RunAgent could not do — the exec.command end
//     journal entry and the agent's return to `online` — which are emitted
//     only once the runtime is CONFIRMED gone, never before (#2626 review:
//     a running agent must not be marked available).
type detachedHold struct {
	runID               string
	containerID         string
	agentSlug           string
	execID              string
	requireExecTerminal bool
	loopDetected        bool // the loop guard ended it, see LoopDetectedOrigin
	limitReached        bool // its own time limit ended it, which is no cancellation
	restop              bool // a protected run that has to end, and did not yet
	startUnknown        bool // the runtime never confirmed the start, see endUnknownStart
	settled             bool // it ruled out a late one; only the watcher uses this
	req                 AgentRunRequest
	release             func()
	finalize            func()
	once                sync.Once
	alertAfter          time.Duration
	done                chan struct{}
	startedAt           time.Time
}

// detachedWatchCap is an alert deadline, never permission to reopen admission.
// After the alert, polling backs off while the safety fence stays in place.
const detachedWatchCap = 24 * time.Hour

// leftoverLookMaxGap bounds the growing time between two looks for what the
// ended agent of a held run left behind. Each look is an exec in its container.
const leftoverLookMaxGap = 30 * time.Second

// Holds are keyed by run: runs admitted concurrently before a hold appeared
// must each retain their capacity and cleanup ownership when they detach.
func (o *Orchestrator) registerDetachedHold(h *detachedHold, poll time.Duration) error {
	if poll <= 0 {
		poll = defaultDetachedPollInterval
	}
	o.detachedMu.Lock()
	if _, exists := o.detached[h.runID]; exists {
		o.detachedMu.Unlock()
		return fmt.Errorf("run %s already carries a detached hold", h.runID)
	}
	h.done = make(chan struct{})
	o.detached[h.runID] = h
	o.detachedMu.Unlock()
	go o.watchDetachedHold(h, poll)
	return nil
}

// detachedHoldRunID reports the run a hold names for agentID, if any. The
// admission path turns this into ErrAgentDetachedBusy.
func (o *Orchestrator) detachedHoldRunID(agentID string) (string, bool) {
	o.detachedMu.Lock()
	defer o.detachedMu.Unlock()
	for _, h := range o.detached {
		if h.req.AgentID == agentID {
			return h.runID, true
		}
	}
	return "", false
}

// watchDetachedHold polls the runtime until the provider confirms it is gone,
// then does the terminal bookkeeping in the right order: journal end, agent
// online, unregister, slot release — all AFTER confirmation, none before.
//
// Probe errors keep the hold and retry: "cannot answer" is not "gone", and
// dropping the hold on an unreachable container is the inference this whole
// mechanism exists to refuse. Every tenth tick, or minute, re-attempts a bounded stop,
// because a wedged exec that ignored one signal may honour the next.
func (o *Orchestrator) watchDetachedHold(h *detachedHold, poll time.Duration) {
	if h.req.strictContentPrivacy {
		defer func() {
			if recover() != nil {
				// A failed observer proves nothing about runtime death. Keep
				// the hold, admission and capacity; never publish the panic
				// value or stack. Supervision recovery requires a separate
				// trusted confirmation, not terminal bookkeeping here.
				if o.logger != nil {
					o.logger.Error("private detached supervision interrupted; runtime remains unconfirmed", "run_id", h.runID)
				}
			}
		}()
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	alertAfter := h.alertAfter
	if alertAfter <= 0 {
		alertAfter = detachedWatchCap
	}
	capTimer := time.NewTimer(alertAfter)
	defer capTimer.Stop()
	ticks := 0
	// The stop is asked for again every tenth look, and at least once a minute
	// when the looks have slowed down.
	restopEvery := 10 * poll
	if restopEvery > time.Minute {
		restopEvery = time.Minute
	}
	restopped := time.Now()
	restopDue := func() bool {
		if time.Since(restopped) < restopEvery-restopEvery/10 {
			return false
		}
		restopped = time.Now()
		return true
	}
	var nextLook time.Time
	lookGap := poll
	for {
		select {
		case <-h.done:
			return
		case <-capTimer.C:
			o.loggerForRun(h.req).Error("detached runtime still unconfirmed; retaining admission and capacity, backing off probes", "agent_id", h.req.AgentID, "run_id", h.runID)
			if poll < time.Minute {
				t.Reset(time.Minute)
			}
			capTimer.Reset(detachedWatchCap)
		case <-t.C:
			if h.startUnknown {
				if o.endUnknownStart(h) {
					return
				}
				continue
			}
			if h.requireExecTerminal {
				ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
				stopped, code, err := o.legacyRunStoppedOnce(ctx, RunLocation{ContainerID: h.containerID, AgentSlug: h.agentSlug, RunID: h.runID, Managed: h.req.managedLaunch != nil}, h.execID)
				if err == nil && stopped {
					cancel()
					// The end is certain, its reason may not be: a run whose
					// stop never got through has simply finished.
					o.closeDetachedHoldAs(h, true, o.stopDelivered(h.runID) || isStopExit(code, false))
					return
				}
				// A container removed while the stop confirmation is pending
				// leaves no exec to inspect; its absence is the proof, as in
				// the other branches. Without it this hold retries forever
				// and never releases admission, capacity, HOME or credentials.
				absent, absentErr := o.containerRuntimeAbsent(ctx, h.containerID)
				cancel()
				if absentErr == nil && absent {
					o.closeDetachedHold(h, true)
					return
				}
				continue
			}
			if h.req.strictContentPrivacy {
				// Private runs execute directly. An absent tmux session is
				// not evidence that this original native exec has stopped.
				ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
				terminal := false
				uncertain := h.execID == ""
				stopExit := false
				if h.execID != "" {
					running, code, err := o.container.ExecInspect(ctx, h.execID)
					terminal = err == nil && !running
					uncertain = err != nil
					stopExit = terminal && (code == 143 || code == 137)
				}
				if uncertain {
					absent, err := o.containerRuntimeAbsent(ctx, h.containerID)
					terminal = err == nil && absent
				}
				cancel()
				if terminal {
					o.closeDetachedHoldAs(h, true, stopExit || h.requireExecTerminal)
					return
				}
				continue
			}
			if h.req.HostOutputDir != "" {
				ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
				raw, readErr := o.state.Get(ctx, "agent_runs", h.runID)
				var run RunState
				terminal := false
				if readErr == nil && json.Unmarshal(raw, &run) == nil {
					if snapshot, err := o.ReadRetainedRunResult(ctx, run); err == nil && snapshot.Complete && (snapshot.Result.Reason == "exited" || o.forcedHostEndConfirmed(ctx, run, snapshot)) {
						terminal = true
					}
				}
				if !terminal {
					run.ContainerID = h.containerID
					ended, err := RunRuntimeEnded(ctx, o.container, run)
					terminal = err == nil && ended
				}
				if !terminal && run.ID == h.runID && !time.Now().Before(nextLook) {
					// A stop may have ended the agent without confirming it, and
					// no later one can. This is the proof its work is settled by.
					ended, why, err := o.RunEndedLeavingNothing(ctx, run)
					terminal = err == nil && ended
					if strings.HasSuffix(why, heldByLook) { // what it left may work for hours
						nextLook = time.Now().Add(lookGap)
						if lookGap *= 2; lookGap > leftoverLookMaxGap {
							lookGap = leftoverLookMaxGap
						}
					}
				}
				cancel()
				if terminal {
					o.closeProtectedHostHold(h)
					return
				}
				if h.restop && !o.leaving.Load() && restopDue() {
					o.restopProtectedHold(h)
				}
				continue
			}
			ticks++
			ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
			alive, err := o.RunIsAliveAt(ctx, RunLocation{
				ContainerID: h.containerID, AgentSlug: h.agentSlug, RunID: h.runID, Managed: h.req.managedLaunch != nil,
			})
			cancel()
			switch {
			case err == nil && !alive:
				o.closeDetachedHold(h, true)
				return
			case err == nil && alive:
				if restopDue() && o.restopDetachedHold(h) {
					return
				}
			default:
				// Unanswerable, not gone. Throttled: an unreachable
				// container fails every tick and the log must not become
				// the outage.
				if ticks%10 == 1 {
					o.loggerForRun(h.req).Warn("detached hold: could not probe the runtime; holding the agent and slot",
						"agent_id", h.req.AgentID, "run_id", h.runID, "error", err)
				}
			}
		}
	}
}

// restopProtectedHold asks again for the end of a protected run. Its output
// says when that end is proven, see watchDetachedHold.
func (o *Orchestrator) restopProtectedHold(h *detachedHold) {
	ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
	defer cancel()
	if _, err := o.StopRunAt(ctx, RunLocation{
		ContainerID: h.containerID, AgentSlug: h.agentSlug, RunID: h.runID, Managed: h.req.managedLaunch != nil,
	}); err != nil {
		o.loggerForRun(h.req).Debug("protected hold: the agent did not end yet", "agent_id", h.req.AgentID, "run_id", h.runID, "error", err)
	}
}

// restopDetachedHold re-sends the stop signal to a hold's runtime, bounded.
func (o *Orchestrator) restopDetachedHold(h *detachedHold) bool {
	ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
	defer cancel()
	stopped, err := o.StopRunAt(ctx, RunLocation{
		ContainerID: h.containerID, AgentSlug: h.agentSlug, RunID: h.runID, Managed: h.req.managedLaunch != nil,
	})
	switch {
	case err != nil:
		o.loggerForRun(h.req).Warn("detached hold: re-stop attempt failed", "agent_id", h.req.AgentID, "run_id", h.runID, "error", err)
	case stopped:
		// Confirmed gone by the stop itself; the next tick's Alive probe
		// would see it too, but the bookkeeping does not need to wait.
		o.closeDetachedHold(h, true)
		return true
	case !stopped:
		o.loggerForRun(h.req).Warn("detached hold: runtime ignored the re-stop signal", "agent_id", h.req.AgentID, "run_id", h.runID)
	}
	return false
}

// closeDetachedHold performs the terminal bookkeeping, exactly once per hold:
// the exec.command end journal entry (confirmed, with how the watch ended),
// the agent's return to online, the unregister, and the run-slot release.
//
// A hold registered by the cancellation branch (requireExecTerminal) records
// the run as cancelled: its caller stopped it, as RunAgent's own confirmed
// cancellation does with exit 143/137. Every other hold records failed.
func (o *Orchestrator) closeDetachedHold(h *detachedHold, confirmedGone bool) {
	o.closeDetachedHoldAs(h, confirmedGone, h.requireExecTerminal)
}

func (o *Orchestrator) closeDetachedHoldAs(h *detachedHold, confirmedGone, cancelled bool) {
	// Uncertainty must never become a terminal event or free capacity.
	if !confirmedGone {
		return
	}
	h.once.Do(func() {
		if h.limitReached && !o.stopAsked(h.runID) && !o.agentStopRequested(h.runID) {
			cancelled = false
		}
		if cancelled {
			o.lookForLateStop(h)
		}
		// Keep the admission fence through cleanup and terminal bookkeeping.
		if h.finalize != nil {
			h.finalize()
		}
		ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
		defer cancel()
		end := map[string]any{"detached": true, "confirmed_gone": true}
		if h.loopDetected {
			end["reason"] = LoopDetectedOrigin
		}
		o.emitExecEnd(ctx, h.req, h.execID, journalCmdView{argv: []string{"<detached exec>"}}, "info",
			fmt.Sprintf("%s: detached exec confirmed gone (%s)", h.agentSlug, time.Since(h.startedAt).Round(time.Second)),
			h.startedAt, end)
		o.recordDetachedConfirmedGone(h.req, h.runID, cancelled, h.loopDetected)
		o.detachedMu.Lock()
		other := false
		for _, hold := range o.detached {
			if hold != h && hold.req.AgentID == h.req.AgentID {
				other = true
				break
			}
		}
		if other {
			// Retire this completed hold in the same critical section as
			// checking its peers. Otherwise two simultaneous completions can
			// both see the other and neither restores the agent's presence.
			// The remaining hold still fences admission until its own cleanup
			// and terminal bookkeeping finish.
			delete(o.detached, h.runID)
		}
		o.detachedMu.Unlock()
		if !other {
			// Keep the last hold registered through the presence update, but
			// do not hold detachedMu across external tracker I/O.
			o.markAgentOnline(ctx, h.req, map[string]any{"reason": "detached_exec_confirmed_gone"})
			o.detachedMu.Lock()
			delete(o.detached, h.runID)
			o.detachedMu.Unlock()
		}
		o.stopEscalations.Delete(h.runID)
		h.release()
		if h.done != nil {
			close(h.done)
		}
	})
}

// Protected captures retain terminal/outcome authority in server replay. This
// watcher only releases resources after a natural complete stream or an
// authoritatively absent container. Losing only the observer never restops it.
func (o *Orchestrator) closeProtectedHostHold(h *detachedHold) {
	h.once.Do(func() {
		if h.finalize != nil {
			h.finalize()
		}
		o.detachedMu.Lock()
		delete(o.detached, h.runID)
		other := false
		for _, hold := range o.detached {
			if hold.req.AgentID == h.req.AgentID {
				other = true
				break
			}
		}
		o.detachedMu.Unlock()
		if !other {
			o.markAgentOnline(context.Background(), h.req, map[string]any{"reason": "protected_capture_terminal"})
		}
		o.stopEscalations.Delete(h.runID)
		h.release()
		if h.done != nil {
			close(h.done)
		}
	})
}

// DetachedConfirmedGoneOrigin is the StopOrigin of a run whose detached exec
// its hold confirmed gone. The server projects the pending journal entry as
// run.failed, because no trustworthy exit result survived detachment (#5511).
const DetachedConfirmedGoneOrigin = "detached_confirmed_gone"

// LoopDetectedOrigin is the StopOrigin of a background run its loop guard ended
// and whose process was proven gone only later. Nobody asked for that stop.
const LoopDetectedOrigin = "loop_detected"

// detachedPersistAttempts bounds the retries of the terminal write. The
// hold is already releasing; a lost write would leave the run RUNNING with
// no owner until the next restart, which is the bug this replaced.
const detachedPersistAttempts = 3

// recordDetachedConfirmedGone settles a confirmed-gone detached run exactly
// like other terminal transitions: the runtime record becomes terminal, the
// matching agent.run.* audit row is written, and the journal terminal goes
// through the durable stop outbox. Nobody else writes it: callers that saw
// ErrDetachedStillRunning deliberately left the run open for this owner.
// A stopped run projects as run.cancelled with the recorded stop origin,
// falling back to agent_stop. A run ended by its loop guard fails with
// LoopDetectedOrigin, unless somebody asked to stop it while it was held.
// Other runs fail with DetachedConfirmedGoneOrigin.
//
// Only a still-running record changes. A concurrent terminal writer (a
// confirmed agent stop, a caller that recorded its own outcome) keeps its
// outcome, and no second audit row is written for it.
func (o *Orchestrator) recordDetachedConfirmedGone(req AgentRunRequest, runID string, cancelled, loopDetected bool) {
	status, origin := "error", DetachedConfirmedGoneOrigin
	if cancelled {
		status, origin = "cancelled", "agent_stop"
	}
	if loopDetected {
		origin = LoopDetectedOrigin
	}
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		// Without an atomic store there is no durable outbox; keep the
		// previous record update and still audit the transition.
		ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
		defer cancel()
		if loopDetected && !o.stopAsked(runID) {
			status = "error"
		}
		o.failRun(ctx, req, runID, status)
		return
	}
	var err error
	for attempt := 0; attempt < detachedPersistAttempts; attempt++ {
		var changed bool
		var settled string
		settled, changed, err = o.persistDetachedTerminal(atomic, runID, status, origin)
		if err == nil {
			if changed {
				ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
				o.recordRunAudit(ctx, req, runID, settled)
				cancel()
			}
			return
		}
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	o.loggerForRun(req).Error("detached hold: could not persist the confirmed-gone run", "run_id", runID, "error", err)
}

// persistDetachedTerminal is one bounded attempt with its own deadline, so
// time spent in finalize or the journal cannot starve the write. settled is the
// status it recorded: while nobody knew whether the agent had started, a stop
// stored up to this write is what ended the run.
func (o *Orchestrator) persistDetachedTerminal(atomic provider.AtomicStateProvider, runID, status, origin string) (settled string, changed bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), preflightExecTimeout)
	defer cancel()
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil {
		return status, false, err
	}
	if raw == nil {
		return status, false, nil // no runtime record to settle; never create one here
	}
	_, startUnknown := o.unknownStarts.Load(runID)
	var seen RunState
	if startUnknown && json.Unmarshal(raw, &seen) == nil && seen.StopRequest != nil {
		o.stopAndLook(ctx, RunLocation{ContainerID: seen.ContainerID, AgentSlug: seen.AgentSlug, RunID: runID, Managed: seen.ManagedLaunch != nil})
	}
	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	mayFinish := false
	err = atomic.Update(ctx, "agent_runs", runID, func(raw []byte) ([]byte, error) {
		mayFinish, settled = false, status
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if current.Status != "running" {
			return raw, nil
		}
		// A stop stored after the last look was not looked for. That is not the
		// same as nothing left, and only this write knows of every stop.
		settledOrigin := origin
		if origin == LoopDetectedOrigin && status == "cancelled" {
			// The guard's own stop is no cancellation. A person's is, and the
			// stop of a whole agent may be known in memory only.
			if current.StopRequest == nil && !o.stopAsked(runID) {
				settled = "error"
			} else {
				settledOrigin = "agent_stop"
			}
		}
		if startUnknown && current.StopRequest != nil {
			settled, settledOrigin = "cancelled", "agent_stop"
		}
		// A chat stop ends only the reply. Read its origin here as the
		// request can arrive between the last check and this write.
		if settled == "cancelled" && current.StopRequest != nil && current.StopRequest.Origin != "" {
			settledOrigin = current.StopRequest.Origin
		}
		mayFinish = settled == "cancelled" &&
			(o.StopLeftCommands(runID) || current.StopRequest != nil && !o.leftoversLookedFor(runID))
		current.Status, current.LastActivity = settled, time.Now()
		current.StopJournalPending, current.StopOrigin = true, settledOrigin
		current.CommandMayFinish = mayFinish
		data, err := json.Marshal(current)
		changed = err == nil
		return data, err
	})
	if err == nil && mayFinish {
		o.noteCommandsLeft(runID) // whoever waits for this stop is told the same
	}
	return settled, changed, err
}
