package orchestrator

import (
	"sync"
	"time"
)

// Stop signals per adapter (chat v5, B2).
//
// `codex exec` closes its turn only on SIGINT (it sends turn/interrupt and
// exits); it does not handle SIGTERM, so a TERM loses the turn. A stop of a
// Codex run therefore starts with SIGINT to the run's process group and
// escalates to SIGTERM and then SIGKILL if the process outlives the grace
// periods. Every other adapter starts with SIGTERM and escalates the same way:
// a person's stop ends the run also when its CLI does not listen.
const (
	codexInterruptGrace = 5 * time.Second
	stopTermGrace       = 3 * time.Second
)

// stopSignalFor picks the signal for a stop attempt that started elapsed ago.
// The result is a kill(1) signal name.
func stopSignalFor(adapter string, elapsed time.Duration) string {
	term := time.Duration(0)
	if adapter == (codexAdapter{}).Name() {
		term = codexInterruptGrace
	}
	switch {
	case elapsed < term:
		return "INT"
	case elapsed < term+stopTermGrace:
		return "TERM"
	default:
		return "KILL"
	}
}

// stopEscalation remembers when the first stop attempt of a run was made and
// whether an interrupt was delivered.
type stopEscalation struct {
	adapter     string
	mu          sync.Mutex
	first       time.Time
	interrupted bool
	tree        []string // see run_stop_tree.go
	cliAlive    bool
	recorded    bool // a probe found the CLI's own process record
	direct      bool // the exec's own process is the CLI
	asked       bool // a person's stop of a run this process did not start
}

// trackStopAdapter registers a run's adapter for its stop, and forgets the
// stop's state when the run ends. A run that goes over to a hold has not ended;
// the hold still stops it and forgets the state itself.
func (o *Orchestrator) trackStopAdapter(runID, adapter string) func() {
	if runID == "" {
		return func() {}
	}
	o.stopEscalations.Store(runID, &stopEscalation{adapter: adapter})
	return func() {
		if !o.runHeld(runID) {
			o.stopEscalations.Delete(runID)
		}
	}
}

func (o *Orchestrator) runHeld(runID string) bool {
	o.detachedMu.Lock()
	defer o.detachedMu.Unlock()
	return o.detached[runID] != nil
}

// forgetEndedStop drops the state of a recovered run that is confirmed gone.
// A run this process still owns, or holds, keeps it until its own end.
func (o *Orchestrator) forgetEndedStop(runID string) {
	if _, owned := o.agentRuns.Load(runID); !owned && !o.runHeld(runID) {
		o.stopEscalations.Delete(runID)
	}
}

// stopEscalationFor also serves a run this process did not start, recovered
// after a restart. Its state goes once the run is confirmed gone.
func (o *Orchestrator) stopEscalationFor(runID string) *stopEscalation {
	value, _ := o.stopEscalations.LoadOrStore(runID, &stopEscalation{})
	return value.(*stopEscalation)
}

// stopSignal returns the signal for this stop attempt of runID. The first
// call starts the grace clock.
func (o *Orchestrator) stopSignal(runID string) string {
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	defer e.mu.Unlock()
	now := o.stopClock()
	if e.first.IsZero() {
		e.first = now
	}
	sig := stopSignalFor(e.adapter, now.Sub(e.first))
	if sig == "INT" {
		e.interrupted = true
	}
	return sig
}

// stopInterrupted reports whether a stop of runID delivered SIGINT.
func (o *Orchestrator) stopInterrupted(runID string) bool {
	value, ok := o.stopEscalations.Load(runID)
	if !ok {
		return false
	}
	e := value.(*stopEscalation)
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.interrupted
}

func (o *Orchestrator) stopClock() time.Time {
	if o.stopNow != nil {
		return o.stopNow()
	}
	return time.Now()
}

// isStopExit reports whether an exit code after an explicit stop is the
// stop's own result. 143/137 are TERM/KILL, 130 is INT and 129 the hang-up of
// a killed tmux session. Codex exits with
// its own nonzero code after an interrupt, so once SIGINT was delivered any
// nonzero exit is the stop.
func isStopExit(code int, interrupted bool) bool {
	switch code {
	case 143, 137, 130, 129:
		return true
	}
	return interrupted && code != 0
}
