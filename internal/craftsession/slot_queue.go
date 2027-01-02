package craftsession

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// slotQueuePoll is how often the first in line looks again by itself. A freed
// slot wakes it at once; this covers a slot freed without an announcement (the
// reaper, a worker that died).
const slotQueuePoll = 250 * time.Millisecond

type (
	slotWaitKey     struct{}
	slotTurnKey     struct{}
	slotReservedKey struct{}
	slotShareKey    struct{}
)

// slotShare is what is left of the time that several operations may wait.
type slotShare struct {
	mu   sync.Mutex
	left time.Duration
}

// take returns how much of limit may still be waited.
func (s *slotShare) take(limit time.Duration) time.Duration {
	if s == nil {
		return limit
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return min(limit, s.left)
}

func (s *slotShare) spend(waited time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.left -= waited
}

type slotWait struct {
	limit   time.Duration
	recheck func(context.Context) error
}

// WaitForSlot makes the operations started with ctx wait in line for a free
// slot, at most limit and at most a third of the time ctx has left, so the
// operation itself keeps most of it. Without it, or with a limit of zero, a
// busy manager answers ErrBusy at once.
//
// recheck, if given, runs after a wait, once the operation has its slot and
// before the document is opened: whoever asked may have lost the right to it
// meanwhile. Its error ends the operation.
func WaitForSlot(ctx context.Context, limit time.Duration, recheck func(context.Context) error) context.Context {
	return context.WithValue(ctx, slotWaitKey{}, &slotWait{limit: limit, recheck: recheck})
}

// WithReservation marks ctx as the holder of ReserveHostedExclusive. Its
// operations go first in line: those ahead of it may be waiting for the very
// reservation it holds.
func WithReservation(ctx context.Context) context.Context {
	return context.WithValue(ctx, slotReservedKey{}, true)
}

// ShareSlotWait bounds the waits of all operations started with ctx together:
// one action of a person can take several, and only the person's wait counts.
// The time the operations themselves take is not part of it.
func ShareSlotWait(ctx context.Context, total time.Duration) context.Context {
	return context.WithValue(ctx, slotShareKey{}, &slotShare{left: total})
}

// slotQueue serves waiting operations in the order they came. The managers of
// one WorkerBudget share it. The zero value is ready.
type slotQueue struct {
	mu      sync.Mutex
	waiting []*slotTurn
}

// slotTurn is the place of one operation in the line.
type slotTurn struct {
	queue  *slotQueue
	want   *slotWait
	wake   chan struct{} // capacity 1: an announcement is never lost
	waited bool          // used only by the operation itself
}

// first takes a place in line, unless it has one, and reports whether it is
// this operation's turn.
func (q *slotQueue) first(t *slotTurn, ahead bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !slices.Contains(q.waiting, t) {
		if ahead {
			q.waiting = slices.Insert(q.waiting, 0, t)
		} else {
			q.waiting = append(q.waiting, t)
		}
	}
	return q.waiting[0] == t
}

// freed lets the first in line look again.
func (q *slotQueue) freed() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.wakeLocked()
}

// freedUnlessBusy is freed for an attempt that failed with err. One that was
// answered ErrBusy held nothing anybody waits for. It is the first in line
// itself, so an announcement would only send it round again at once.
func (q *slotQueue) freedUnlessBusy(err error) {
	if !errors.Is(err, ErrBusy) {
		q.freed()
	}
}

func (q *slotQueue) wakeLocked() {
	if len(q.waiting) > 0 {
		select {
		case q.waiting[0].wake <- struct{}{}:
		default:
		}
	}
}

// leave gives the place up. Safe on a nil turn and more than once.
func (t *slotTurn) leave() {
	if t == nil {
		return
	}
	t.queue.mu.Lock()
	defer t.queue.mu.Unlock()
	if i := slices.Index(t.queue.waiting, t); i >= 0 {
		t.queue.waiting = slices.Delete(t.queue.waiting, i, i+1)
		t.queue.wakeLocked()
	}
}

func slotTurnOf(ctx context.Context) *slotTurn {
	t, _ := ctx.Value(slotTurnKey{}).(*slotTurn)
	return t
}

// admitted ends the wait of an operation that has its slot: the next in line
// may look (it can share the same document), and a right that may have been
// lost during the wait is checked again.
func (t *slotTurn) admitted(ctx context.Context) error {
	t.leave()
	if t == nil || !t.waited || t.want.recheck == nil {
		return nil
	}
	return t.want.recheck(ctx)
}

func (m *Manager) slots() *slotQueue {
	if b := m.cfg.WorkerBudget; b != nil {
		return &b.queue
	}
	return &m.queue
}

// inTurn runs try, and again each time a slot frees while it answers ErrBusy,
// as WaitForSlot asked. Nothing was opened while it waited, so an operation
// that gives up, or whose ctx ends, is still answered ErrBusy.
func (m *Manager) inTurn(ctx context.Context, try func(context.Context) error) error {
	want, _ := ctx.Value(slotWaitKey{}).(*slotWait)
	if want == nil || want.limit <= 0 {
		return try(ctx)
	}
	share, _ := ctx.Value(slotShareKey{}).(*slotShare)
	limit := share.take(want.limit)
	if limit <= 0 {
		return try(ctx)
	}
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(deadline)/3)
	}
	turn := &slotTurn{queue: m.slots(), want: want, wake: make(chan struct{}, 1)}
	defer turn.leave()
	ahead, _ := ctx.Value(slotReservedKey{}).(bool)
	attempt := context.WithValue(ctx, slotTurnKey{}, turn)
	expired := time.NewTimer(limit)
	defer expired.Stop()
	poll := time.NewTicker(slotQueuePoll)
	defer poll.Stop()
	started := time.Now()
	for {
		if err := ctx.Err(); err != nil && turn.waited {
			return errors.Join(ErrBusy, err)
		}
		if turn.queue.first(turn, ahead) {
			tried := time.Now()
			if err := try(attempt); !errors.Is(err, ErrBusy) {
				share.spend(tried.Sub(started))
				return err
			}
		}
		turn.waited = true
		select {
		case <-ctx.Done():
			return errors.Join(ErrBusy, ctx.Err())
		case <-expired.C:
			share.spend(time.Since(started))
			return ErrBusy
		case <-turn.wake:
		case <-poll.C:
		}
	}
}
