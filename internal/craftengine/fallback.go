package craftengine

import (
	"context"
	"errors"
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
type Fallback struct {
	primary, secondary Engine
	warn               func(reason string, cause error)
	now                func() time.Time

	mu       sync.Mutex
	last     string
	reason   string
	degraded bool
	failures int       // of primary, in a row
	retryAt  time.Time // when primary may be tried after a failure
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
// be used at all (reason says why, generically); it warns on first use.
func NewDegraded(secondary Engine, reason string, warn func(reason string, cause error)) (*Fallback, error) {
	f, err := NewFallback(nil, secondary, warn)
	if err != nil {
		return nil, err
	}
	f.degraded, f.reason = true, reason
	return f, nil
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
	if primary, failures := f.takePrimary(); primary != nil {
		err := primary.Run(ctx, dir, args, stdout, stderr)
		if err == nil || !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrFailed) {
			f.served()
			return err
		}
		if reason, counted := f.refused(failures); counted && f.warn != nil {
			f.warn(reason, err)
		}
	} else if f.primary == nil {
		f.warned.Do(func() {
			if f.warn != nil {
				f.warn(f.reason, nil)
			}
		})
	}
	f.runs.Add(1)
	f.mu.Lock()
	f.last = f.secondary.Runtime()
	f.mu.Unlock()
	return f.secondary.Run(ctx, dir, args, stdout, stderr)
}

// Prepare prepares the engine Run would use: the worker while it is available,
// otherwise the in-process engine. The in-process engine is not compiled ahead
// while the worker serves: that would hold a second compiled copy in the server
// for a fallback that is rarely used. Logs name the runtime prepared.
func (f *Fallback) Prepare(ctx context.Context) error {
	if primary := f.primaryIfAvailable(); primary != nil {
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
