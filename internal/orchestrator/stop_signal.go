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
// periods. Every other adapter keeps SIGTERM, as before.
const (
	codexInterruptGrace = 5 * time.Second
	codexTermGrace      = 10 * time.Second
)

// stopSignalFor picks the signal for a stop attempt that started elapsed ago.
// The result is a kill(1) signal name.
func stopSignalFor(adapter string, elapsed time.Duration) string {
	if adapter != (codexAdapter{}).Name() {
		return "TERM"
	}
	switch {
	case elapsed < codexInterruptGrace:
		return "INT"
	case elapsed < codexInterruptGrace+codexTermGrace:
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
}

// trackStopAdapter registers a run whose stop is adapter specific. Only Codex
// needs it; other adapters keep the plain TERM path without state.
func (o *Orchestrator) trackStopAdapter(runID, adapter string) func() {
	if runID == "" || adapter != (codexAdapter{}).Name() {
		return func() {}
	}
	o.stopEscalations.Store(runID, &stopEscalation{adapter: adapter})
	return func() { o.stopEscalations.Delete(runID) }
}

// stopSignal returns the signal for this stop attempt of runID. The first
// call starts the grace clock. Unknown runs get TERM.
func (o *Orchestrator) stopSignal(runID string) string {
	value, ok := o.stopEscalations.Load(runID)
	if !ok {
		return "TERM"
	}
	e := value.(*stopEscalation)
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
// stop's own result. 143/137 are TERM/KILL and 130 is INT. Codex exits with
// its own nonzero code after an interrupt, so once SIGINT was delivered any
// nonzero exit is the stop.
func isStopExit(code int, interrupted bool) bool {
	switch code {
	case 143, 137, 130:
		return true
	}
	return interrupted && code != 0
}
