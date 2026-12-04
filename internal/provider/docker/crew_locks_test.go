package docker

import (
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// TestCrewOperationGate_SameCrewSerializes proves the per-crew gate prevents
// the "Conflict: container name already in use" race that bit us when
// dispatching N issues to the same crew in the same instant. Two
// concurrent callers for the same crew_id must see each other.
func TestCrewOperationGate_SameCrewSerializes(t *testing.T) {
	p := &Provider{}

	first := p.crewOperationGate("crew-A")
	second := p.crewOperationGate("crew-A")

	if first != second {
		t.Fatal("two crewOperationGate calls for the same crew_id must return the same gate")
	}
}

// Different crews → different gates, so unrelated crews still
// dispatch in parallel.
func TestCrewOperationGate_DifferentCrewsParallel(t *testing.T) {
	p := &Provider{}

	a := p.crewOperationGate("crew-A")
	b := p.crewOperationGate("crew-B")

	if a == b {
		t.Fatal("different crew_ids must get distinct gates")
	}
}

// Concurrent first-time access to the same crew_id from many goroutines
// must still return one shared gate (LoadOrStore vs raw Store
// regression check).
func TestCrewOperationGate_ConcurrentInit(t *testing.T) {
	p := &Provider{}

	const N = 100
	var wg sync.WaitGroup
	results := make([]*provider.RuntimeUseGate, N)
	wg.Add(N)
	for i := 0; i < N; i++ {
		i := i
		go func() {
			defer wg.Done()
			results[i] = p.crewOperationGate("crew-X")
		}()
	}
	wg.Wait()

	for i := 1; i < N; i++ {
		if results[0] != results[i] {
			t.Fatalf("goroutine %d got a different gate from goroutine 0 — LoadOrStore was bypassed", i)
		}
	}
}

// Verifies that holding the lock for one crew does NOT block calls for
// another crew — different crew dispatches must remain parallel even
// when one crew is mid-create.
func TestCrewOperationGate_OneCrewLockedOthersFree(t *testing.T) {
	p := &Provider{}
	releaseA, err := p.crewOperationGate("crew-A").Exclusive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseA()

	done := make(chan struct{})
	go func() {
		releaseB, err := p.crewOperationGate("crew-B").Exclusive(t.Context())
		if err != nil {
			t.Error(err)
			return
		}
		releaseB()
		close(done)
	}()

	select {
	case <-done:
		// good — other crews are unaffected
	case <-time.After(2 * time.Second):
		t.Fatal("crew-B gate was blocked by crew-A's lock — they should be independent")
	}
}
