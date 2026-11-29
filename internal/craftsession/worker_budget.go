package craftsession

import "sync"

// WorkerBudget prevents hosted and legacy workers from spending memory at the
// same time. Managers sharing the budget retain their own per-mode limits.
// Its zero value is ready to use.
type WorkerBudget struct {
	mu       sync.Mutex
	managers map[*Manager]int
}

func (b *WorkerBudget) acquire(m *Manager) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for peer, active := range b.managers {
		if peer.cfg.HostedGridcraft != m.cfg.HostedGridcraft && active > 0 {
			return nil, ErrBusy
		}
	}
	// Keep admission locked until the operating system confirms worker exit.
	// All opposite-mode entries are idle because no caller holds admission.
	for peer := range b.managers {
		if peer.cfg.HostedGridcraft != m.cfg.HostedGridcraft {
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
	m.mu.Lock()
	idle := make([]*Session, 0, len(m.open))
	for key, entry := range m.open {
		if entry.refs == 0 && entry.sess != nil {
			idle = append(idle, entry.sess)
			delete(m.open, key)
		}
	}
	m.mu.Unlock()
	for _, session := range idle {
		session.Close()
	}
}
