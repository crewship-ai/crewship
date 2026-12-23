package craftengine

import (
	"context"
	"sync"
)

type backgroundKey struct{}

// Background marks a run of a worker, such as a card's preview or the PDF of a
// drawing. It has a place of its own, one per engine, so it never takes one
// from people who open or save a document. It runs in the worker process or not
// at all (Fallback), and its failures are not counted against people's.
func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

func inBackground(ctx context.Context) bool { return ctx.Value(backgroundKey{}) != nil }

// turns has a one-place channel for each application and module digest.
var turns sync.Map

// Turn waits until no other worker uses e in the background and returns what
// ends the turn. A worker takes it before its clock starts, so waiting for the
// other one's document does not count as work on its own. The error is ctx's.
func Turn(ctx context.Context, e Engine) (done func(), err error) {
	held, _ := turns.LoadOrStore(e.Application()+"/"+e.SHA256(), make(chan struct{}, 1))
	turn := held.(chan struct{})
	select {
	case turn <- struct{}{}:
		return sync.OnceFunc(func() { <-turn }), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// places are the runs one engine may have at a time.
type places struct{ people, background chan struct{} }

func newPlaces(n int) places { return places{make(chan struct{}, n), make(chan struct{}, 1)} }

func (p places) of(ctx context.Context) chan struct{} {
	if inBackground(ctx) {
		return p.background
	}
	return p.people
}
