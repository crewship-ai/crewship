package craftsession

import (
	"crypto/sha256"
	"sync"
)

// WorkerBudget allows one resident workbook worker across all its managers.
// Multiple callers may share that manager's one session for the same document.
// Its zero value is ready to use.
type WorkerBudget struct {
	mu       sync.Mutex
	managers map[*Manager]int
	// queue holds the operations of all managers that wait for the worker.
	queue slotQueue
}

func (b *WorkerBudget) acquire(m *Manager) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for peer, active := range b.managers {
		if peer != m && active > 0 {
			return nil, ErrBusy
		}
	}
	// Keep admission locked until the operating system confirms worker exit.
	// All other managers are idle because no caller holds their admission.
	for peer := range b.managers {
		if peer != m {
			peer.closeIdle()
		}
	}
	if b.managers == nil {
		b.managers = make(map[*Manager]int)
	}
	b.managers[m]++
	return sync.OnceFunc(func() {
		b.mu.Lock()
		if active, registered := b.managers[m]; registered {
			b.managers[m] = active - 1
		}
		b.mu.Unlock()
	}), nil
}

func (m *Manager) closeIdle() {
	m.closeIdleExcept("", [sha256.Size]byte{})
}

func (m *Manager) closeIdleExcept(keepKey string, digest [sha256.Size]byte) {
	m.mu.Lock()
	idle := make([]*Session, 0, len(m.open))
	for key, entry := range m.open {
		if entry.refs == 0 && entry.sess != nil && (keepKey == "" || key != keepKey || entry.sess.openedDigest != digest) {
			idle = append(idle, entry.sess)
			delete(m.open, key)
		}
	}
	m.mu.Unlock()
	for _, session := range idle {
		session.Close()
	}
}
