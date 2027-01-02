package craftagent

import (
	"context"
	"strconv"
	"sync"
)

// MemoryLedger is an in-memory Ledger: idempotence of request ids and the
// agent versions undo may restore, for the lifetime of the server process.
// A restart forgets it; the Store's compare and swap still refuses a second
// apply over a moved head, so a forgotten request id cannot apply twice over
// the same base (it answers version_moved).
// memoryLedgerCap bounds the remembered request ids.
const memoryLedgerCap = 20000

type MemoryLedger struct {
	mu      sync.Mutex
	hashes  map[string]string
	done    map[string]*Outcome
	agentOf map[string]int64
}

func (l *MemoryLedger) init() {
	if l.hashes == nil {
		l.hashes, l.done, l.agentOf = map[string]string{}, map[string]*Outcome{}, map[string]int64{}
	}
}

func (l *MemoryLedger) Claim(_ context.Context, b Binding, id, hash string) (*Outcome, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.init()
	key := b.RunID + "|" + b.Document.PageID + "|" + id
	if prev, ok := l.hashes[key]; ok {
		if prev != hash {
			return nil, Refuse(ReasonRequestReused, nil)
		}
		if out := l.done[key]; out != nil {
			return out, nil
		}
		return nil, Refuse(ReasonInFlight, nil)
	}
	if len(l.hashes) >= memoryLedgerCap {
		// Bounded memory: forget everything at once (see MemoryLedger).
		l.hashes, l.done, l.agentOf = nil, nil, nil
		l.init()
	}
	l.hashes[key] = hash
	return nil, nil
}

func (l *MemoryLedger) Finish(_ context.Context, b Binding, id string, out Outcome) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.init()
	key := b.RunID + "|" + b.Document.PageID + "|" + id
	if _, claimed := l.hashes[key]; !claimed {
		return nil // abandoned
	}
	if prev := l.done[key]; prev != nil && prev.Status == StatusSaved && (out.Status != StatusSaved || out.Version != prev.Version) {
		return nil // a saved answer is never replaced (review M3)
	}
	o := out
	l.done[key] = &o
	if out.Status == StatusSaved && out.Undo == nil {
		l.agentOf[agentKey(b, out.Version)] = out.BaseVersion
	}
	return nil
}

func (l *MemoryLedger) Abandon(_ context.Context, b Binding, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.init()
	key := b.RunID + "|" + b.Document.PageID + "|" + id
	if l.done[key] == nil {
		delete(l.hashes, key)
	}
	return nil
}

func (l *MemoryLedger) AgentVersion(_ context.Context, b Binding, v int64) (int64, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.init()
	base, ok := l.agentOf[agentKey(b, v)]
	return base, ok, nil
}

func agentKey(b Binding, v int64) string {
	return b.WorkspaceID + "|" + b.Document.PageID + "|" + strconv.FormatInt(v, 10)
}
