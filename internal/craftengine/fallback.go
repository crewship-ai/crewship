package craftengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// RuntimeStatus says which runtime really served the engine commands, so a
// quiet fallback to the in-process engine is visible to an administrator.
type RuntimeStatus struct {
	// Runtime is what served the last run: RuntimeProcess or RuntimeWASM.
	Runtime string
	// Degraded is true when the worker process was wanted but the in-process
	// engine runs instead (it is slower and cannot be killed mid-run).
	Degraded bool
	// Reason is a short, generic cause (no paths or engine output).
	Reason string
	// FallbackRuns counts runs the in-process engine served instead of a worker.
	FallbackRuns int64
}

// StatusReporter is implemented by engines that can say what really runs.
type StatusReporter interface{ Status() RuntimeStatus }

// Fallback runs on primary and, only when primary says the engine cannot run
// at all here (ErrUnavailable: no spawnable binary, no writable temp directory),
// on secondary. A run that started and failed (ErrFailed) is never retried.
//
// A primary that could not run is tried again by a later run, after a pause
// that doubles, and given up for good after maxPrimaryFailures in a row. Each
// of these failures goes to warn with its cause, and Status keeps the facts.
//
// A run in the background (Background) is primary's or fails: nobody waits for
// it, and it reads documents nobody has opened, so it stays out of the server's
// own process. It tries primary each time, its caller pauses. A failure is not
// counted, so it does not use up the tries of people's runs; a success shows
// that primary works again, for them too.
//
// Without a primary (NewDegraded), work in the background also tries to get
// one, after a pause; from then on everybody uses it.
type Fallback struct {
	secondary Engine
	warn      func(reason string, cause error)
	now       func() time.Time
	start     func(context.Context) (Engine, error) // makes primary; may be nil

	mu       sync.Mutex
	primary  Engine
	last     string
	reason   string
	degraded bool
	closed   bool      // starts no worker any more
	failures int       // of primary, in a row
	retryAt  time.Time // when primary may be tried, or started, again
	runs     atomic.Int64
	warned   sync.Once
}

const (
	maxPrimaryFailures = 5
	primaryPause       = time.Minute // after the first failure
)

// NewFallback combines two engines of the same application and module digest.
func NewFallback(primary, secondary Engine, warn func(reason string, cause error)) (*Fallback, error) {
	if secondary == nil || primary != nil && (primary.Application() != secondary.Application() || primary.SHA256() != secondary.SHA256()) {
		return nil, ErrUnavailable
	}
	return &Fallback{primary: primary, secondary: secondary, warn: warn, now: time.Now}, nil
}

// NewDegraded is the in-process engine standing in for a worker that could not
// be used at all (reason says why, generically); it warns on first use. start,
// if any, makes the worker's engine once it can be used: a server that is slow
// when it starts must not stay without one until the next restart.
func NewDegraded(secondary Engine, reason string, start func(context.Context) (Engine, error), warn func(reason string, cause error)) (*Fallback, error) {
	f, err := NewFallback(nil, secondary, warn)
	if err != nil {
		return nil, err
	}
	f.degraded, f.reason = true, reason
	f.start, f.retryAt = start, f.now().Add(primaryPause)
	return f, nil
}

// worker is primary for a run in the background, started now if there is none
// yet and its pause is over.
func (f *Fallback) worker(ctx context.Context) (Engine, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, ErrClosed
	}
	primary, start, now := f.primary, f.start, f.now()
	try := primary == nil && start != nil && !now.Before(f.retryAt)
	if try {
		f.retryAt = now.Add(primaryPause) // one at a time
	}
	f.mu.Unlock()
	if primary != nil {
		return primary, nil
	}
	if !try {
		return nil, fmt.Errorf("%w: no worker process", ErrUnavailable)
	}
	primary, err := start(ctx)
	if err == nil && (primary == nil || primary.Application() != f.Application() || primary.SHA256() != f.SHA256()) {
		err = errors.New("another engine")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		f.retryAt = f.now().Add(primaryPause)
		return nil, fmt.Errorf("%w: no worker process: %v", ErrUnavailable, err)
	}
	if f.closed {
		// Closed while it started: nothing has used it, so this does not wait.
		_ = closeWorker(ctx, primary)
		return nil, ErrClosed
	}
	f.primary, f.degraded, f.reason, f.last = primary, false, "", ""
	return primary, nil
}

func (f *Fallback) primaryIfAvailable() Engine {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.degraded {
		return nil
	}
	return f.primary
}

func (f *Fallback) Application() string { return f.secondary.Application() }
func (f *Fallback) SHA256() string      { return f.secondary.SHA256() }
func (f *Fallback) Root(dir string) string {
	return f.secondary.Root(dir)
}

// Runtime is the runtime that served the last run, or the intended one before any run.
func (f *Fallback) Runtime() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last != "" {
		return f.last
	}
	if f.primary != nil && !f.degraded {
		return f.primary.Runtime()
	}
	return f.secondary.Runtime()
}

// Status reports what really ran.
func (f *Fallback) Status() RuntimeStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	runtime := f.last
	if runtime == "" {
		runtime = f.secondary.Runtime()
		if f.primary != nil && !f.degraded {
			runtime = f.primary.Runtime()
		}
	}
	return RuntimeStatus{Runtime: runtime, Degraded: f.degraded, Reason: f.reason, FallbackRuns: f.runs.Load()}
}

// takePrimary returns primary when this run may use it, and which failure in a
// row it would be. After a failure only one run at a time tries it again.
func (f *Fallback) takePrimary() (primary Engine, failures int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.primary == nil || f.failures >= maxPrimaryFailures {
		return nil, 0
	}
	if f.failures > 0 {
		now := f.now()
		if now.Before(f.retryAt) {
			return nil, 0
		}
		f.retryAt = now.Add(f.pause())
	}
	return f.primary, f.failures
}

// pause is how long primary rests after the failures so far.
func (f *Fallback) pause() time.Duration { return primaryPause << max(f.failures-1, 0) }

// served records a run of primary.
func (f *Fallback) served() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last, f.degraded, f.reason, f.failures = f.primary.Runtime(), false, "", 0
}

// refused records that primary could not run. Runs that failed side by side
// count as one failure; it reports whether this one counted.
func (f *Fallback) refused(failures int) (reason string, counted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures != failures {
		return "", false
	}
	f.failures++
	f.degraded, f.reason = true, "the worker process could not start"
	if f.failures >= maxPrimaryFailures {
		f.reason += "; it will not be tried again until the server restarts"
	}
	f.retryAt = f.now().Add(f.pause())
	return f.reason, true
}

func (f *Fallback) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	if inBackground(ctx) {
		primary, err := f.worker(ctx)
		if err != nil {
			return err
		}
		err = primary.Run(ctx, dir, args, stdout, stderr)
		if err == nil || errors.Is(err, ErrFailed) {
			f.served()
		}
		return err
	}
	primary, failures := f.takePrimary()
	if primary != nil {
		err := primary.Run(ctx, dir, args, stdout, stderr)
		if err == nil || !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrFailed) {
			f.served()
			return err
		}
		if errors.Is(err, ErrClosed) { // the server stops: no failure of the worker
			return err
		}
		if reason, counted := f.refused(failures); counted && f.warn != nil {
			f.warn(reason, err)
		}
	} else if reason := f.missing(); reason != "" {
		f.warned.Do(func() {
			if f.warn != nil {
				f.warn(reason, nil)
			}
		})
	}
	f.runs.Add(1)
	f.mu.Lock()
	f.last = f.secondary.Runtime()
	f.mu.Unlock()
	return f.secondary.Run(ctx, dir, args, stdout, stderr)
}

// missing says why there is no primary, or nothing when there is one.
func (f *Fallback) missing() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.primary != nil {
		return ""
	}
	return f.reason
}

// Prepare prepares the engine Run would use: the worker while it is available,
// otherwise the in-process engine. The in-process engine is not compiled ahead
// while the worker serves: that would hold a second compiled copy in the server
// for a fallback that is rarely used. Logs name the runtime prepared.
func (f *Fallback) Prepare(ctx context.Context) error {
	primary := f.primaryIfAvailable()
	if inBackground(ctx) {
		var err error
		if primary, err = f.worker(ctx); err != nil {
			return err
		}
	}
	if primary != nil {
		if p, ok := primary.(Preparer); ok {
			return p.Prepare(ctx)
		}
		return nil
	}
	if p, ok := f.secondary.(Preparer); ok {
		return p.Prepare(ctx)
	}
	return nil
}

// Close closes the worker engine, which removes its module file, and starts no
// other one. The in-process engine is left alone: it holds only memory, and
// closing it would wait for a compile that cannot be interrupted.
func (f *Fallback) Close(ctx context.Context) error {
	f.mu.Lock()
	f.closed = true
	primary := f.primary
	f.mu.Unlock()
	return closeWorker(ctx, primary)
}

func closeWorker(ctx context.Context, e Engine) error {
	if worker, ok := e.(interface{ Close(context.Context) error }); ok {
		return worker.Close(ctx)
	}
	return nil
}
