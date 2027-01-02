package ws

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrStopNotTaken refuses a stop that this server could neither carry out nor
// leave behind for the next one. Nobody may be told that it was accepted.
var ErrStopNotTaken = errors.New("ws: the server could not take the stop")

type runStopKey struct{}

// RunStop is the way a person's stop enters one run. The stop is stored first
// and acts second: a server that is already going down may still accept it,
// and only its successor can finish it.
type RunStop struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelCauseFunc
	record func() (stored bool, err error)
	asked  atomic.Bool
}

// NewRunStop derives the context of a run that a person may stop. End releases it.
func NewRunStop(parent context.Context) (context.Context, *RunStop) {
	s := &RunStop{}
	ctx, cancel := context.WithCancelCause(context.WithValue(parent, runStopKey{}, s))
	s.ctx, s.cancel = ctx, cancel
	return ctx, s
}

// End releases the run's context once the run has returned.
func (s *RunStop) End() { s.cancel(nil) }

// Request takes a person's stop. An error means that nothing was accepted.
func (s *RunStop) Request() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := false
	if s.record != nil {
		var err error
		if stored, err = s.record(); err != nil {
			return errors.Join(ErrStopNotTaken, err)
		}
	}
	// A context that the server's shutdown has ended no longer carries a stop.
	if !stored && s.ctx.Err() != nil && !StopRequested(s.ctx) {
		return ErrStopNotTaken
	}
	s.asked.Store(true)
	s.cancel(ErrExplicitStopRequested)
	return nil
}

// Requested reports whether a person has asked for the stop. It asks for nothing.
func (s *RunStop) Requested() bool { return StopRequested(s.ctx) }

// OnStopRequest registers how a stop of the run behind ctx is stored. record
// reports whether a record of the run exists that now carries the stop.
func OnStopRequest(ctx context.Context, record func() (stored bool, err error)) {
	if s, ok := ctx.Value(runStopKey{}).(*RunStop); ok {
		s.mu.Lock()
		s.record = record
		s.mu.Unlock()
	}
}

// StopRequested reports whether a person asked to stop the run behind ctx, also
// when the server's shutdown had ended its context before.
func StopRequested(ctx context.Context) bool {
	if errors.Is(context.Cause(ctx), ErrExplicitStopRequested) {
		return true
	}
	s, ok := ctx.Value(runStopKey{}).(*RunStop)
	return ok && s.asked.Load()
}
