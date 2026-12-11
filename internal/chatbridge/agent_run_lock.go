package chatbridge

import (
	"context"
	"sync"
	"time"
)

// AgentRunLock implements the same per-key exclusivity CAS as
// tryMarkRunStart/markRunEnd (see steer.go), generalised into its own type so
// it can be shared across packages instead of being reinvented per caller.
//
// This producer-side lock preserves the existing busy/queue behavior for
// chat, assignments, scheduler and routine agent steps. It is keyed by AgentID,
// whereas Bridge's activeRuns map tracks the active turn of a particular chat.
// Webhooks, direct runs and peer queries do not acquire this lock. RunAgent now
// enforces the serial profile for all callers at the common runtime boundary,
// including these producers, and retains its reservation for detached runtimes.
// Neither process-local lock supplies durable shared admission or a mailbox;
// migration of the producer queues remains tracked in #2643.
//
// Named a lock, not a gate: it is a lock ON AN AGENT (keyed by agent id),
// held for the duration of one live RunAgent exec — "lock" says what it is
// more precisely than "gate", and keeps it out of grep range of the
// unrelated pipeline integrations gate (pipeline.ErrTestRunGateFailed and
// its TestRunGate_* tests in internal/api/pipeline_integrations_gate_test.go),
// which is a different, pre-existing concept.
type AgentRunLock struct {
	mu     sync.Mutex
	active map[string]int
	// released[key] is closed when key's last claim ends, waking Acquire
	// callers; it exists only while someone waits on a held key.
	released map[string]chan struct{}
	// onRelease, when set, runs on its own goroutine each time key's last
	// claim ends, whichever door held it (chat, assignment, scheduler).
	onRelease func(key string)
	// byAcquire[key]: the live claim came through Acquire (a pipeline step
	// or an owned assignment), not a chat's TryStart.
	byAcquire map[string]bool
	// reserved[key]: until when a release is handed to the chat mailbox.
	// Acquire does not claim a reserved key; TryStart does and ends the
	// reservation, and so does Unreserve.
	reserved map[string]time.Time
	// mailboxWaiting, when set, reports whether chats wait for key.
	mailboxWaiting func(key string) bool
}

// mailboxHandoff bounds how long a release stays reserved for the chat
// mailbox when its waker never claims it.
const mailboxHandoff = 5 * time.Second

// SetOnRelease registers fn to run after key's last claim ends. The bridge
// uses it to start the chat messages that wait for the agent (mailbox).
func (l *AgentRunLock) SetOnRelease(fn func(key string)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onRelease = fn
}

// SetMailboxWaiting registers fn, which reports from memory whether chats
// wait in key's mailbox. With it, a release by an Acquire holder goes to a
// waiting chat first, so back-to-back pipeline steps or assignments, which
// call Acquire again the moment they end, cannot take every release while a
// chat waits. Chat and background then alternate; a release by a chat
// stays open to both, so a waiting assignment is not starved either.
func (l *AgentRunLock) SetMailboxWaiting(fn func(key string) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mailboxWaiting = fn
}

// Unreserve ends a mailbox reservation of key that the mailbox did not use
// and wakes the Acquire callers waiting behind it.
func (l *AgentRunLock) Unreserve(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.reserved[key]; !ok {
		return
	}
	delete(l.reserved, key)
	l.wakeWaitersLocked(key)
}

func (l *AgentRunLock) wakeWaitersLocked(key string) {
	if ch, ok := l.released[key]; ok {
		close(ch)
		delete(l.released, key)
	}
}

// NewAgentRunLock returns an empty AgentRunLock.
func NewAgentRunLock() *AgentRunLock {
	return &AgentRunLock{active: make(map[string]int), released: make(map[string]chan struct{}), byAcquire: make(map[string]bool), reserved: make(map[string]time.Time)}
}

// TryStart atomically claims the run slot for key: it succeeds (and marks a
// run started) only if no run is currently active for this key; otherwise it
// leaves the counter untouched and reports failure. Counter, not bool, so a
// caller that (legitimately, elsewhere) allows overlapping claims for the
// same key doesn't have one finishing run clear the slot out from under
// another still-live one — mirrors markRunStart/markRunEnd's rationale.
func (l *AgentRunLock) TryStart(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[key] > 0 {
		return false
	}
	l.active[key]++
	delete(l.reserved, key)
	return true
}

// Acquire claims the run slot for key like TryStart, but when the key is
// held it waits for the holder to end instead of failing. It returns false,
// without claiming, once ctx is done. Every release wakes all waiters and
// one of them wins the claim; the rest wait for the next release. There is
// no FIFO between waiters, and nothing survives the process.
func (l *AgentRunLock) Acquire(ctx context.Context, key string) bool {
	for {
		l.mu.Lock()
		var wait time.Duration
		if l.active[key] == 0 {
			if until, ok := l.reserved[key]; ok {
				wait = time.Until(until)
				if wait <= 0 {
					delete(l.reserved, key)
				}
			}
			if wait <= 0 {
				l.active[key]++
				l.byAcquire[key] = true
				l.mu.Unlock()
				return true
			}
		}
		ch, ok := l.released[key]
		if !ok {
			ch = make(chan struct{})
			l.released[key] = ch
		}
		l.mu.Unlock()
		var timer *time.Timer
		var expired <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			expired = timer.C
		}
		select {
		case <-ch:
		case <-expired:
		case <-ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return false
		}
	}
}

// End releases one claim on key, deleting the entry at zero so the map
// doesn't grow unbounded. Guards against underflow so a stray extra call
// can never wedge a key permanently "busy".
func (l *AgentRunLock) End(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[key] <= 1 {
		delete(l.active, key)
		if l.byAcquire[key] && l.mailboxWaiting != nil && l.mailboxWaiting(key) {
			l.reserved[key] = time.Now().Add(mailboxHandoff)
		}
		delete(l.byAcquire, key)
		l.wakeWaitersLocked(key)
		if l.onRelease != nil {
			go l.onRelease(key)
		}
		return
	}
	l.active[key]--
}

// InFlight reports whether at least one run is currently claimed for key.
func (l *AgentRunLock) InFlight(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active[key] > 0
}
