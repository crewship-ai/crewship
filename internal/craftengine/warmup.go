package craftengine

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Engine preparation runs in the background, never in a person's request.
//
// A Craft engine's one-time setup (writing its module, the cold wazero compile
// into the server's compile cache) takes seconds on a quiet host and minutes on
// a busy one. It starts right after a server start, an installation or the live
// activation of a new version, one engine at a time, and readiness does not
// wait for it. A request that needs an engine before its preparation finished
// waits for that same preparation (never a second compile) for a short while,
// and is otherwise told that the engine is still being prepared.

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
	once    sync.Once
	done    chan struct{}
	err     error
	started time.Time
}

type warmer struct {
	mu    sync.Mutex
	state map[Engine]*preparation
	queue chan Engine
	start sync.Once
	// budget and logger are variables for tests.
	budget time.Duration
	logger func() *slog.Logger
}

var engines = &warmer{state: map[Engine]*preparation{}, queue: make(chan Engine, 64), budget: PrepareBudget, logger: slog.Default}

func (w *warmer) prep(e Engine) *preparation {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.state[e]
	if p == nil {
		p = &preparation{done: make(chan struct{})}
		w.state[e] = p
	}
	return p
}

// run prepares e once; every caller shares the one preparation.
func (w *warmer) run(e Engine, p *preparation, pr Preparer) {
	p.once.Do(func() {
		p.started = time.Now()
		log, budget := w.logger(), w.budget
		attrs := []any{"application", e.Application(), "runtime", e.Runtime(), "engine_sha256", short(e.SHA256())}
		log.Info("Craft engine preparation started", attrs...)
		finished := make(chan struct{})
		go func() {
			select {
			case <-finished:
			case <-time.After(budget):
				log.Warn("Craft engine preparation is taking longer than expected", append(attrs, "budget", budget)...)
			}
		}()
		p.err = pr.Prepare(context.Background())
		close(finished)
		took := time.Since(p.started).Round(time.Millisecond)
		switch {
		case errors.Is(p.err, ErrNotCompiled):
			log.Warn("Craft engine prepared without a compiled module; each run compiles it", append(attrs, "duration", took)...)
		case p.err != nil:
			log.Warn("Craft engine preparation failed", append(attrs, "duration", took, "error", p.err)...)
		default:
			log.Info("Craft engine preparation finished", append(attrs, "duration", took)...)
		}
		close(p.done)
	})
}

// Warm queues e's preparation in the background. Engines are prepared one at a
// time in the order they were queued; an engine without setup is ignored.
func Warm(e Engine) {
	pr, ok := e.(Preparer)
	if !ok {
		return
	}
	engines.start.Do(func() {
		go func() {
			for next := range engines.queue {
				engines.run(next, engines.prep(next), next.(Preparer))
			}
		}()
	})
	select {
	case engines.queue <- e:
	default:
		// The queue is full: prepare this one on its own rather than drop it.
		go engines.run(e, engines.prep(e), pr)
	}
}

// WaitPrepared waits at most wait for e's preparation, starting it now when no
// background preparation has (a person's request does not queue behind other
// engines; the compile cache still compiles one module at a time). It never starts a second compile. ErrPreparing
// means the preparation is still running; a failed preparation returns nil and
// leaves its error to Run, which reports it as it always has.
func WaitPrepared(ctx context.Context, e Engine, wait time.Duration) error {
	pr, ok := e.(Preparer)
	if !ok {
		return nil
	}
	p := engines.prep(e)
	select {
	case <-p.done:
		return nil
	default:
	}
	go engines.run(e, p, pr)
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
	select {
	case <-engines.prep(e).done:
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
// (its router shut down), so a replaced engine is not kept alive by it.
func Forget(e Engine) {
	if e == nil {
		return
	}
	engines.mu.Lock()
	delete(engines.state, e)
	engines.mu.Unlock()
}
