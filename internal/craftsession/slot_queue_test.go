package craftsession

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

type slotQueueRig struct {
	hosted, legacy *Manager
	budget         WorkerBudget
	book           []byte
}

func newSlotQueueRig(t *testing.T) *slotQueueRig {
	r := &slotQueueRig{book: hostedBudgetWorkbook(t)}
	manager := func(hosted bool) *Manager {
		return newMgr(t, func(c *Config) { c.HostedGridcraft, c.WorkerBudget = hosted, &r.budget })
	}
	r.hosted, r.legacy = manager(true), manager(false)
	return r
}

func (r *slotQueueRig) load() ([]byte, error) { return r.book, nil }

func (r *slotQueueRig) key(page string) HostedWorkbookKey {
	return HostedWorkbookKey{WorkspaceID: "w", PageID: page, Version: 1, EnginePin: "pin"}
}

// open starts one operation of the given kind on page.
func (r *slotQueueRig) open(ctx context.Context, kind, page string) (func(), error) {
	var release func()
	var err error
	switch kind {
	case "read":
		_, release, err = r.hosted.AcquireHostedReader(ctx, r.key(page), r.load)
	case "write":
		_, release, err = r.hosted.OpenHostedWriteFromRead(ctx, r.key(page), r.load)
	case "legacy":
		_, release, err = r.legacy.Acquire(ctx, page, doc(""))
	case "reserve":
		release, err = r.hosted.ReserveHostedExclusiveWithin(ctx)
	}
	return release, err
}

// inLine waits until n operations wait.
func (r *slotQueueRig) inLine(t *testing.T, n int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		r.budget.queue.mu.Lock()
		got := len(r.budget.queue.waiting)
		r.budget.queue.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d operations wait, want %d", got, n)
		}
	}
}

// Four people each work with their own Sheet in the same second. There is one
// engine worker, so each operation waits for it and none is refused.
func TestFourSheetsAtOnceAllGetTheirTurn(t *testing.T) {
	r := newSlotQueueRig(t)
	ctx := WaitForSlot(t.Context(), time.Minute, nil)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			<-start
			for _, kind := range []string{"read", "write", "legacy"} {
				release, err := r.open(ctx, kind, fmt.Sprint("sheet-", i))
				if err != nil {
					t.Errorf("sheet %d, %s: %v", i, kind, err)
					continue
				}
				time.Sleep(5 * time.Millisecond)
				release()
			}
		})
	}
	close(start)
	wg.Wait()
	r.inLine(t, 0)
}

func TestSlotsAreGivenInTheOrderTheyWereAskedFor(t *testing.T) {
	r := newSlotQueueRig(t)
	ctx := WaitForSlot(t.Context(), time.Minute, nil)
	hold, err := r.open(ctx, "write", "held")
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{"read", "legacy", "write", "reserve", "read", "legacy"}
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i, kind := range kinds {
		wg.Go(func() {
			release, err := r.open(ctx, kind, fmt.Sprint("sheet-", i))
			if err != nil {
				t.Errorf("%s: %v", kind, err)
				return
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			// The next one is let in only by the release.
			time.Sleep(10 * time.Millisecond)
			release()
		})
		r.inLine(t, i+1)
	}
	hold()
	wg.Wait()
	if !slices.Equal(order, []int{0, 1, 2, 3, 4, 5}) {
		t.Fatalf("served in the order %v", order)
	}
}

func TestAWaitForASlotEnds(t *testing.T) {
	r := newSlotQueueRig(t)
	hold, err := r.open(t.Context(), "write", "held")
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	for _, kind := range []string{"read", "write", "legacy", "reserve"} {
		// Without a wish to wait the answer comes at once.
		if _, err := r.open(t.Context(), kind, "other"); !errors.Is(err, ErrBusy) {
			t.Fatalf("%s did not answer busy: %v", kind, err)
		}
		started := time.Now()
		if _, err := r.open(WaitForSlot(t.Context(), 30*time.Millisecond, nil), kind, "other"); !errors.Is(err, ErrBusy) || time.Since(started) < 30*time.Millisecond {
			t.Fatalf("%s at its limit: %v after %s", kind, err, time.Since(started))
		}
		ended := make(chan error, 1)
		canceled, cancel := context.WithCancel(WaitForSlot(t.Context(), time.Hour, nil))
		go func() { _, err := r.open(canceled, kind, "other"); ended <- err }()
		r.inLine(t, 1)
		cancel()
		select {
		case err := <-ended:
			if !errors.Is(err, ErrBusy) || !errors.Is(err, context.Canceled) {
				t.Fatalf("%s ended while it waited: %v", kind, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s kept waiting after its request ended", kind)
		}
		r.inLine(t, 0)
	}
	// A short operation waits only a third of the time it has.
	short, stop := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer stop()
	if _, err := r.open(WaitForSlot(short, time.Hour, nil), "read", "other"); !errors.Is(err, ErrBusy) || short.Err() != nil {
		t.Fatalf("the wait took all the time of the operation: %v", err)
	}
}

// Whoever lost the right to a Sheet while waiting never opens it, and gives
// the slot to the next one.
func TestRightsAreCheckedAgainAfterTheWait(t *testing.T) {
	gone := errors.New("access ended")
	for _, kind := range []string{"read", "write", "legacy", "reserve"} {
		t.Run(kind, func(t *testing.T) {
			r := newSlotQueueRig(t)
			checks := 0
			refuse := func(context.Context) error { checks++; return gone }
			// No wait, no second check: the caller has just checked.
			release, err := r.open(WaitForSlot(t.Context(), time.Minute, refuse), kind, "held")
			if err != nil || checks != 0 {
				t.Fatalf("a free slot: %v after %d checks", err, checks)
			}
			before := launches.Load()
			ended := make(chan error, 1)
			go func() {
				_, err := r.open(WaitForSlot(t.Context(), time.Minute, refuse), "write", "other")
				ended <- err
			}()
			r.inLine(t, 1)
			release()
			if err := <-ended; !errors.Is(err, gone) || checks != 1 || launches.Load() != before {
				t.Fatalf("after the wait: %v, %d checks, %d new workers", err, checks, launches.Load()-before)
			}
			next, err := r.open(t.Context(), "write", "next")
			if err != nil {
				t.Fatalf("the refused operation kept the slot: %v", err)
			}
			next()
		})
	}
}

// An undo reserves the hosted workers and then works through the legacy
// manager. It must not stand behind an operation that waits for its reservation.
func TestTheHolderOfAReservationGoesFirst(t *testing.T) {
	r := newSlotQueueRig(t)
	ctx := WaitForSlot(t.Context(), time.Minute, nil)
	busy, err := r.open(ctx, "legacy", "busy")
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := r.open(ctx, "reserve", "")
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		release, err := r.open(ctx, "read", "other")
		if err == nil {
			release()
		}
		ended <- err
	}()
	r.inLine(t, 1)
	holder := make(chan error, 1)
	go func() {
		release, err := r.open(WithReservation(ctx), "legacy", "undo")
		if err == nil {
			release()
		}
		holder <- err
	}()
	r.inLine(t, 2)
	busy()
	select {
	case err := <-holder:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the holder waits for an operation that waits for it")
	}
	reserved()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

// Readers of one document share its worker, also when they had to wait.
func TestReadersThatWaitedShareOneWorker(t *testing.T) {
	r := newSlotQueueRig(t)
	ctx := WaitForSlot(t.Context(), time.Minute, nil)
	hold, err := r.open(ctx, "write", "held")
	if err != nil {
		t.Fatal(err)
	}
	before := launches.Load()
	var together, wg sync.WaitGroup
	together.Add(3)
	for i := range 3 {
		wg.Go(func() {
			release, err := r.open(ctx, "read", "shared")
			together.Done()
			if err != nil {
				t.Error(err)
				return
			}
			together.Wait() // released only once all three hold it
			release()
		})
		r.inLine(t, i+1)
	}
	hold()
	wg.Wait()
	if n := launches.Load() - before; n != 1 {
		t.Fatalf("three readers of one document started %d workers", n)
	}
}

// The first in line looks when a slot frees and four times a second. Its own
// failed attempt must not wake it: it would keep one processor busy, and a
// write hashes the whole workbook each time.
func TestTheFirstInLineDoesNotWakeItself(t *testing.T) {
	for _, tc := range []struct{ held, waits string }{
		{"read", "read"}, {"read", "write"},
		{"legacy", "read"}, {"legacy", "write"}, {"legacy", "legacy"},
		{"write", "read"}, {"write", "write"}, {"write", "legacy"}, {"read", "legacy"},
	} {
		t.Run(tc.held+" then "+tc.waits, func(t *testing.T) {
			t.Parallel()
			r := newSlotQueueRig(t)
			hold, err := r.open(t.Context(), tc.held, "held")
			if err != nil {
				t.Fatal(err)
			}
			time.AfterFunc(time.Second, hold)
			m := r.hosted
			if tc.waits == "legacy" {
				m = r.legacy
			}
			tries, loads := 0, 0
			load := func() ([]byte, error) { loads++; return r.book, nil }
			err = m.inTurn(WaitForSlot(t.Context(), time.Minute, nil), func(ctx context.Context) error {
				tries++
				var release func()
				var err error
				switch tc.waits {
				case "read":
					_, release, err = m.acquireHostedReader(ctx, "other", load)
				case "write":
					_, release, err = m.tryHostedWrite(ctx, "other", load, true)
				case "legacy":
					_, release, err = m.acquireManaged(ctx, "other", doc(""))
				}
				if err == nil {
					release()
				}
				return err
			})
			if err != nil || tries < 2 || tries > 8 || loads > 8 {
				t.Fatalf("waited a second: %v after %d attempts and %d loads", err, tries, loads)
			}
		})
	}
}

// An undo takes several operations. The person waits once for all of them.
func TestOperationsOfOneActionShareTheirWait(t *testing.T) {
	r := newSlotQueueRig(t)
	hold, err := r.open(t.Context(), "write", "held")
	if err != nil {
		t.Fatal(err)
	}
	ctx := ShareSlotWait(WaitForSlot(t.Context(), time.Minute, nil), 200*time.Millisecond)
	started := time.Now()
	for _, kind := range []string{"write", "reserve", "legacy"} {
		if _, err := r.open(ctx, kind, "other"); !errors.Is(err, ErrBusy) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if waited := time.Since(started); waited < 200*time.Millisecond || waited > 2*time.Second {
		t.Fatalf("three operations waited %s together", waited)
	}
	hold()
	release, err := r.open(ctx, "write", "other")
	if err != nil {
		t.Fatalf("a free slot needs no wait: %v", err)
	}
	release()
}
