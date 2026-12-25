package craftengine

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"time"
)

// Engine preparation runs in the background, never in a person's request.
//
// A Craft engine's one-time setup (writing its module, the cold wazero compile
// into the server's compile cache) takes seconds on a quiet host and minutes on
// a busy one. It starts right after a server start, an installation or the live
// activation of a new version and readiness does not wait for it. Every
// preparation goes through one queue and one runs at a time. A request that
// needs an engine before its preparation finished moves it ahead of the engines
// nobody waits for (one already running is left to finish), waits for that same
// preparation (never a second compile) for a short while, and is otherwise told
// that the engine is still being prepared. A preparation that starts while a
// request waits for it compiles with more workers when its module is not too
// large (waitedCompileWorkers, workersFor).

// PrepareBudget is how long one background preparation is expected to take at
// most. Past it the preparation keeps running (a compile cannot be interrupted)
// and a warning names the engine.
const PrepareBudget = 10 * time.Minute

// ErrPreparing means the engine's preparation has not finished yet.
var ErrPreparing = errors.New("craft engine is still being prepared")

// ErrNotCompiled means a preparation finished without a compiled module to
// share: the engine still runs, but each run compiles it again.
var ErrNotCompiled = errors.New("engine module ready but not compiled ahead (no compile cache entry); each run compiles it")

type preparation struct {
	engine  Engine
	done    chan struct{}
	started bool
	// wanted is set once a request waits for it.
	wanted bool
}

// waitedKey marks the preparation of an engine a request waits for.
type waitedKey struct{}

// waitedCompileWorkers is how many compile workers a preparation gets that a
// request waits for: at most four and never more than half of the processors,
// so other requests keep the rest. A large module still gets one (workersFor).
func waitedCompileWorkers() int { return max(1, min(4, runtime.GOMAXPROCS(0)/2)) }

// compileWorkers is the number of compile workers for a preparation under ctx.
// Nobody waits for most of them, and those stay at one.
func compileWorkers(ctx context.Context) int {
	if ctx.Value(waitedKey{}) == nil {
		return 1
	}
	return waitedCompileWorkers()
}

type warmer struct {
	mu    sync.Mutex
	state map[Engine]*preparation
	// wanted and queue are the preparations not started yet: those a request
	// waits for, and those nobody waits for. Each is in the order it was asked.
	wanted, queue []*preparation
	running       bool
	// budget and logger are variables for tests.
	budget time.Duration
	logger func() *slog.Logger
}

var engines = &warmer{state: map[Engine]*preparation{}, budget: PrepareBudget, logger: slog.Default}

// add queues e's preparation unless it is known already, moves it ahead of the
// background ones when a request waits for it, and starts the queue.
func (w *warmer) add(e Engine, wanted bool) *preparation {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.state[e]
	if p == nil {
		p = &preparation{engine: e, done: make(chan struct{}), wanted: wanted}
		w.state[e] = p
		if wanted {
			w.wanted = append(w.wanted, p)
		} else {
			w.queue = append(w.queue, p)
		}
	} else if wanted && !p.started && !p.wanted {
		p.wanted = true
		w.queue = without(w.queue, p)
		w.wanted = append(w.wanted, p)
	}
	if !w.running && len(w.wanted)+len(w.queue) > 0 {
		w.running = true
		go w.work()
	}
	return p
}

func without(list []*preparation, p *preparation) []*preparation {
	return slices.DeleteFunc(list, func(q *preparation) bool { return q == p })
}

// work runs the queued preparations one after another until none is left.
func (w *warmer) work() {
	for {
		w.mu.Lock()
		from := &w.wanted
		if len(*from) == 0 {
			from = &w.queue
		}
		if len(*from) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		p := (*from)[0]
		*from = slices.Delete(*from, 0, 1)
		p.started = true
		wanted := p.wanted
		w.mu.Unlock()
		w.run(p, wanted)
	}
}

func (w *warmer) run(p *preparation, wanted bool) {
	defer close(p.done)
	e, started := p.engine, time.Now()
	log, budget := w.logger(), w.budget
	attrs := []any{"application", e.Application(), "runtime", e.Runtime(), "engine_sha256", short(e.SHA256()), "waited_for", wanted}
	log.Info("Craft engine preparation started", attrs...)
	late := time.AfterFunc(budget, func() {
		log.Warn("Craft engine preparation is taking longer than expected", append(slices.Clone(attrs), "budget", budget)...)
	})
	ctx := context.Background()
	if wanted {
		ctx = context.WithValue(ctx, waitedKey{}, true)
	}
	err := e.(Preparer).Prepare(ctx)
	late.Stop()
	result := append(slices.Clone(attrs), "duration", time.Since(started).Round(time.Millisecond))
	switch {
	case errors.Is(err, ErrNotCompiled):
		log.Warn("Craft engine prepared without a compiled module; each run compiles it", result...)
	case err != nil:
		log.Warn("Craft engine preparation failed", append(result, "error", err)...)
	default:
		log.Info("Craft engine preparation finished", result...)
	}
}

// Warm queues e's preparation in the background, behind the ones queued before
// it; an engine without setup is ignored.
func Warm(e Engine) {
	if _, ok := e.(Preparer); ok {
		engines.add(e, false)
	}
}

// Hurry moves e's preparation ahead of those nobody waits for.
func Hurry(e Engine) {
	if _, ok := e.(Preparer); ok {
		engines.add(e, true)
	}
}

// WaitPrepared waits at most wait for e's preparation, queueing it when nothing
// has. A request goes ahead of the engines nobody waits for; work marked with
// Background keeps its place among them. It never starts a second compile.
// ErrPreparing means the preparation has not finished; a failed preparation
// returns nil and leaves its error to Run, which reports it as it always has.
func WaitPrepared(ctx context.Context, e Engine, wait time.Duration) error {
	if _, ok := e.(Preparer); !ok {
		return nil
	}
	p := engines.add(e, !inBackground(ctx))
	select {
	case <-p.done:
		return nil
	default:
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-p.done:
		return nil
	case <-timer.C:
		return ErrPreparing
	case <-ctx.Done():
		return ErrPreparing
	}
}

// Prepared reports whether e's preparation has finished (or e needs none).
func Prepared(e Engine) bool {
	if _, ok := e.(Preparer); !ok {
		return true
	}
	engines.mu.Lock()
	p := engines.state[e]
	engines.mu.Unlock()
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// Forget drops what the warmer knows about e: called when e no longer serves
// (its router shut down), so a replaced engine is not kept alive by it. A
// preparation not started yet is dropped, and nobody waits for it any longer.
func Forget(e Engine) {
	if e == nil {
		return
	}
	engines.mu.Lock()
	defer engines.mu.Unlock()
	p := engines.state[e]
	if p == nil {
		return
	}
	delete(engines.state, e)
	if !p.started {
		p.started = true
		engines.wanted, engines.queue = without(engines.wanted, p), without(engines.queue, p)
		close(p.done)
	}
}
