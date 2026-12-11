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
	// background[key]: the live claim is not a chat's (TryStart or Acquire:
	// a pipeline step, an assignment), so its release goes to the chat
	// mailbox before anyone else.
	background map[string]bool
	// reserved[key]: a release handed to the chat mailbox (see End).
	reserved map[string]lockReservation
	// mailboxWaiting, when set, reports whether chats wait for key.
	mailboxWaiting func(key string) bool
	// waiting[key]: Acquire callers blocked on key right now.
	waiting map[string]int
}

// lockReservation holds a released key until until, for the chat mailbox
// or, with waiters, for the Acquire callers.
//
// A mailbox reservation is taken only by the mailbox's own claim
// (TryStartChat with mailbox). acquire: Acquire callers wait for it too;
// false after a chat's release, which stays open to them.
//
// waiters: a chat's release while Acquire callers wait and chats still wait
// in the mailbox. Only an Acquire caller takes it. Without it the mailbox's
// waker, which goes straight on to its next item once a chat ends, can win
// every release from a waiting assignment until the mailbox is empty.
type lockReservation struct {
	until   time.Time
	acquire bool
	waiters bool
}

// claimKind says who asks for a key, for reservedLocked.
type claimKind int

const (
	claimTryStart claimKind = iota // TryStart, or a chat send the mailbox did not pick
	claimMailbox                   // the item the chat mailbox picked
	claimAcquire                   // an Acquire caller
)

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
// wait in key's mailbox. With it, every release while chats wait is handed
// to the mailbox first: until the mailbox claims it, gives it back
// (Unreserve) or mailboxHandoff passes, no TryStart takes the agent, so a
// direct chat send, a routine step or an assignment cannot overtake the
// chat that has waited longest. A release by a background holder (a
// pipeline step or an assignment), which may call Acquire again the moment
// it ends, holds back Acquire too; a release by a chat stays open to
// Acquire, so chat and background alternate and a waiting assignment is
// not starved either.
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
	if res, ok := l.reserved[key]; !ok || res.waiters {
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
	return &AgentRunLock{active: make(map[string]int), released: make(map[string]chan struct{}), background: make(map[string]bool), reserved: make(map[string]lockReservation), waiting: make(map[string]int)}
}

// TryStart atomically claims the run slot for key: it succeeds (and marks a
// run started) only if no run is currently active for this key and the key
// is not reserved for the chat mailbox; otherwise it leaves the counter
// untouched and reports failure. Counter, not bool, so a caller that
// (legitimately, elsewhere) allows overlapping claims for the same key
// doesn't have one finishing run clear the slot out from under another
// still-live one — mirrors markRunStart/markRunEnd's rationale. The claim
// is a background one (a pipeline step, an assignment); chat turns use
// TryStartChat.
func (l *AgentRunLock) TryStart(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[key] > 0 || l.reservedLocked(key, claimTryStart) > 0 {
		return false
	}
	l.claimLocked(key, true)
	return true
}

// TryStartChat is TryStart for a chat turn. mailbox is true only for the
// item the chat mailbox picked: it may take a key reserved for the mailbox,
// and ends the reservation. A key reserved for Acquire callers refuses it.
func (l *AgentRunLock) TryStartChat(key string, mailbox bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	by := claimTryStart
	if mailbox {
		by = claimMailbox
	}
	if l.active[key] > 0 || l.reservedLocked(key, by) > 0 {
		return false
	}
	l.claimLocked(key, false)
	return true
}

// reservedLocked returns how long key stays reserved against a claim of
// kind by; 0 when by may take it. An expired reservation is dropped.
func (l *AgentRunLock) reservedLocked(key string, by claimKind) time.Duration {
	res, ok := l.reserved[key]
	if !ok {
		return 0
	}
	wait := time.Until(res.until)
	if wait <= 0 {
		delete(l.reserved, key)
		return 0
	}
	switch {
	case res.waiters:
		if by == claimAcquire {
			return 0
		}
	case by == claimMailbox:
		return 0
	case by == claimAcquire && !res.acquire:
		return 0
	}
	return wait
}

// FreeForMailbox reports whether the chat mailbox's pick could take key now:
// no run holds it and it is not reserved for waiting Acquire callers.
func (l *AgentRunLock) FreeForMailbox(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active[key] == 0 && l.reservedLocked(key, claimMailbox) == 0
}

func (l *AgentRunLock) claimLocked(key string, background bool) {
	l.active[key]++
	delete(l.reserved, key)
	if background {
		l.background[key] = true
	}
}

// Acquire claims the run slot for key like TryStart, but when the key is
// held it waits for the holder to end instead of failing. It returns false,
// without claiming, once ctx is done. Every release wakes all waiters and
// one of them wins the claim; the rest wait for the next release. There is
// no FIFO between waiters, and nothing survives the process. A chat's
// release while Acquire callers wait goes to them before the chat mailbox
// (see End), so a waiting assignment gets the agent between two chats.
func (l *AgentRunLock) Acquire(ctx context.Context, key string) bool {
	// counted: this caller is in waiting[key], from its first wait until
	// it claims or gives up, so a release between two of its wake-ups
	// still sees it waiting.
	counted := false
	for {
		l.mu.Lock()
		var wait time.Duration
		if l.active[key] == 0 {
			if wait = l.reservedLocked(key, claimAcquire); wait <= 0 {
				if counted {
					l.leaveLocked(key)
				}
				l.claimLocked(key, true)
				l.mu.Unlock()
				return true
			}
		}
		ch, ok := l.released[key]
		if !ok {
			ch = make(chan struct{})
			l.released[key] = ch
		}
		if !counted {
			l.waiting[key]++
			counted = true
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
			l.giveUp(key)
			return false
		}
	}
}

func (l *AgentRunLock) leaveLocked(key string) {
	if l.waiting[key] <= 1 {
		delete(l.waiting, key)
		return
	}
	l.waiting[key]--
}

// giveUp ends a waiting Acquire caller that stops waiting without a claim.
// The last caller to give up hands a release reserved for the callers back
// to the chat mailbox, which it held off.
func (l *AgentRunLock) giveUp(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leaveLocked(key)
	if res, ok := l.reserved[key]; ok && res.waiters && l.waiting[key] == 0 && l.active[key] == 0 {
		delete(l.reserved, key)
		if l.onRelease != nil {
			go l.onRelease(key)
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
		if l.mailboxWaiting != nil && l.mailboxWaiting(key) {
			// A background holder's release goes to the mailbox first; a
			// chat's goes to the Acquire callers that wait, if any, so chat
			// and background alternate (otherwise it stays open to them).
			res := lockReservation{until: time.Now().Add(mailboxHandoff), acquire: l.background[key]}
			if !l.background[key] && l.waiting[key] > 0 {
				res = lockReservation{until: res.until, waiters: true}
			}
			l.reserved[key] = res
		}
		delete(l.background, key)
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
