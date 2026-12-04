package docker

import (
	"sync"
	"testing"
	"time"
)

// TestLockForCrew_SameCrewSerializes proves the per-crew lock prevents
// the "Conflict: container name already in use" race that bit us when
// dispatching N issues to the same crew in the same instant. Two
// concurrent callers for the same crew_id must see each other.
func TestLockForCrew_SameCrewSerializes(t *testing.T) {
	p := &Provider{}

	first := p.lockForCrew("crew-A")
	second := p.lockForCrew("crew-A")

	if first != second {
		t.Fatal("two lockForCrew calls for the same crew_id must return the same lock")
	}
}

// Different crews → different locks, so unrelated crews still
// dispatch in parallel.
func TestLockForCrew_DifferentCrewsParallel(t *testing.T) {
	p := &Provider{}

	a := p.lockForCrew("crew-A")
	b := p.lockForCrew("crew-B")

	if a == b {
		t.Fatal("different crew_ids must get distinct locks")
	}
}

// Concurrent first-time access to the same crew_id from many goroutines
// must still return one shared lock (LoadOrStore vs raw Store
// regression check).
func TestLockForCrew_ConcurrentInit(t *testing.T) {
	p := &Provider{}

	const N = 100
	var wg sync.WaitGroup
	results := make([]crewOperationLock, N)
	wg.Add(N)
	for i := 0; i < N; i++ {
		i := i
		go func() {
			defer wg.Done()
			results[i] = p.lockForCrew("crew-X")
		}()
	}
	wg.Wait()

	for i := 1; i < N; i++ {
		if results[0] != results[i] {
			t.Fatalf("goroutine %d got a different lock from goroutine 0 — LoadOrStore was bypassed", i)
		}
	}
}

// Verifies that holding the lock for one crew does NOT block calls for
// another crew — different crew dispatches must remain parallel even
// when one crew is mid-create.
func TestLockForCrew_OneCrewLockedOthersFree(t *testing.T) {
	p := &Provider{}
	a := p.lockForCrew("crew-A")
	if err := a.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer a.unlock()

	done := make(chan struct{})
	go func() {
		b := p.lockForCrew("crew-B")
		if err := b.lock(t.Context()); err != nil {
			t.Error(err)
			return
		}
		b.unlock()
		close(done)
	}()

	select {
	case <-done:
		// good — other crews are unaffected
	case <-time.After(2 * time.Second):
		t.Fatal("crew-B lock was blocked by crew-A's lock — they should be independent")
	}
}
