// Package phasetime records how long the consecutive phases of one operation
// took and logs them as a single line, so a slow agent start can be read
// phase by phase from the server log instead of being reconstructed from the
// container runtime's access log.
package phasetime

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Spans measures consecutive phases. Mark closes the phase that ran since the
// previous mark (or since New). A nil *Spans ignores every call, so callers
// that run without a measurement need no checks. Safe for concurrent use.
type Spans struct {
	mu     sync.Mutex
	start  time.Time
	last   time.Time
	phases []any
	now    func() time.Time
}

// New starts a measurement.
func New() *Spans { return newWithClock(time.Now) }

func newWithClock(now func() time.Time) *Spans {
	t := now()
	return &Spans{start: t, last: t, now: now}
}

// Mark ends the current phase under name. A repeated name gets its own entry.
func (s *Spans) Mark(name string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.now()
	s.phases = append(s.phases, name+"_ms", t.Sub(s.last).Milliseconds())
	s.last = t
}

// Attrs returns the marked phases as slog key/value pairs followed by
// total_ms, the time since New.
func (s *Spans) Attrs() []any {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]any(nil), s.phases...)
	return append(out, "total_ms", s.now().Sub(s.start).Milliseconds())
}

// Log writes one INFO line: msg, the given attributes, then Attrs.
func (s *Spans) Log(logger *slog.Logger, msg string, attrs ...any) {
	if s == nil || logger == nil {
		return
	}
	logger.Info(msg, append(attrs, s.Attrs()...)...)
}

type ctxKey struct{}

// With returns ctx carrying s, so a callee can mark sub-phases of its caller's
// measurement without a new parameter.
func With(ctx context.Context, s *Spans) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, s)
}

// From returns the Spans ctx carries, or nil.
func From(ctx context.Context) *Spans {
	s, _ := ctx.Value(ctxKey{}).(*Spans)
	return s
}
