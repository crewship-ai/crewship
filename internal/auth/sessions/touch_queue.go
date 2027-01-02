package sessions

import (
	"context"
	"sync"
	"time"
)

// Deferred last_used_at writes.
//
// Under load on dev1 (500 users, 17 Dec 2026) the autocommit UPDATE that
// TouchLastUsed issued on the request path was the second most frequent slow
// statement, up to 3.9 s: it held one of the main pool's five connections while
// it waited for SQLite's writer, so a read-only request could stall behind
// another subsystem's write. With WithDeferredTouches the request only records
// the touch in memory; one goroutine per store writes the queued touches in a
// single transaction after LastUsedFlushDelay, and it is the only one that
// waits for the writer. The pattern is the one CLI tokens use
// (internal/api/cli_token_touch.go).
//
// What reads last_used_at, and why the delay is harmless:
//   - The "Active sessions" list and the admin people view show it as "last
//     seen" and sort by it. It was already up to LastUsedThrottle stale.
//   - `crewship session list --warn-stale-days` flags sessions idle for days.
//   - Nothing expires a session from it. Session.Active looks only at
//     revoked_at and expires_at; there is no idle timeout in this codebase. If
//     one is ever added on top of last_used_at it must be far longer than
//     LastUsedThrottle + LastUsedFlushDelay, or flush before reading.
//
// Guarantees kept: a revoked session is never touched (the UPDATE requires
// revoked_at IS NULL in the same statement, and revoking drops a queued
// touch); the stored value never moves backwards; a failed write clears the
// throttle entry, so the next request queues the touch again; and the server
// calls FlushDeferredTouches at shutdown, before the database closes.

const (
	// LastUsedFlushDelay is how long a deferred touch waits before it is
	// written together with every other touch queued meanwhile.
	LastUsedFlushDelay = 5 * time.Second
	// touchQueueCap bounds queued touches per store. A touch that does not
	// fit is not throttled, so the next request for that session retries.
	touchQueueCap = 10000
	// touchWriteTimeout is a backstop for the pool wait; the lock wait is
	// bounded by busy_timeout.
	touchWriteTimeout = time.Minute
)

type touchQueue struct {
	pending map[string]time.Time
	running bool
	flush   chan struct{} // closed to skip the delay
	flushed bool
	done    chan struct{} // closed when the worker exits
}

// deferredStores are the stores with a running touch worker, for
// FlushDeferredTouches.
var deferredStores = struct {
	sync.Mutex
	stores map[*DBStore]struct{}
}{stores: map[*DBStore]struct{}{}}

// WithDeferredTouches makes TouchLastUsed return without touching the
// database; the touch is written in the background (see touch_queue.go). Call
// it once, right after NewDBStore, on the store the auth middleware uses.
func (s *DBStore) WithDeferredTouches() *DBStore {
	s.touchMu.Lock()
	s.deferTouch = true
	if s.touchDelay <= 0 {
		s.touchDelay = LastUsedFlushDelay
	}
	s.touchMu.Unlock()
	return s
}

// enqueueTouch runs with the throttle entry for id already set to at.
func (s *DBStore) enqueueTouch(id string, at time.Time) {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	q := &s.touches
	if q.pending == nil {
		q.pending = map[string]time.Time{}
	}
	if _, queued := q.pending[id]; !queued && len(q.pending) >= touchQueueCap {
		if cur, ok := s.touchCache[id]; ok && cur.Equal(at) {
			delete(s.touchCache, id)
		}
		return
	}
	q.pending[id] = at
	if q.running {
		return
	}
	q.running, q.flushed = true, false
	q.flush, q.done = make(chan struct{}), make(chan struct{})
	deferredStores.Lock()
	deferredStores.stores[s] = struct{}{}
	deferredStores.Unlock()
	go s.runTouches(q.flush, q.done, s.touchDelay)
}

// runTouches writes queued touches until none are left, then exits.
func (s *DBStore) runTouches(flush <-chan struct{}, done chan struct{}, delay time.Duration) {
	defer close(done)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
		case <-flush:
		}
		s.touchMu.Lock()
		batch := s.touches.pending
		s.touches.pending = map[string]time.Time{}
		s.touchMu.Unlock()

		err := s.writeTouches(batch)

		s.touchMu.Lock()
		if err != nil {
			for id, at := range batch {
				if cur, ok := s.touchCache[id]; ok && cur.Equal(at) {
					delete(s.touchCache, id)
				}
			}
		}
		if len(s.touches.pending) == 0 {
			s.touches.running = false
			deferredStores.Lock()
			delete(deferredStores.stores, s)
			deferredStores.Unlock()
			s.touchMu.Unlock()
			return
		}
		s.touchMu.Unlock()
		timer.Reset(delay)
	}
}

func (s *DBStore) writeTouches(batch map[string]time.Time) error {
	if len(batch) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), touchWriteTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	stmt, err := tx.PrepareContext(ctx, `UPDATE user_sessions SET last_used_at = ?
		WHERE id = ? AND revoked_at IS NULL AND last_used_at < ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for id, at := range batch {
		ts := at.UTC().Format(time.RFC3339)
		if _, err := stmt.ExecContext(ctx, ts, id, ts); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Flush writes this store's queued touches now and waits for its worker to
// exit, or for ctx. It reports whether the worker exited.
func (s *DBStore) Flush(ctx context.Context) bool {
	s.touchMu.Lock()
	q := &s.touches
	if !q.running {
		s.touchMu.Unlock()
		return true
	}
	if !q.flushed {
		q.flushed = true
		close(q.flush)
	}
	done := q.done
	s.touchMu.Unlock()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// FlushDeferredTouches flushes every store with queued touches. Server
// shutdown calls it after HTTP has drained and before the database closes.
func FlushDeferredTouches(ctx context.Context) bool {
	deferredStores.Lock()
	stores := make([]*DBStore, 0, len(deferredStores.stores))
	for s := range deferredStores.stores {
		stores = append(stores, s)
	}
	deferredStores.Unlock()
	ok := true
	for _, s := range stores {
		ok = s.Flush(ctx) && ok
	}
	return ok
}
