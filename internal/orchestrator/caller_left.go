package orchestrator

import (
	"context"
	"errors"
)

// ErrCallerLeft is the cause of a context that ends only because whoever waited
// for the run went away: a closed browser, a CLI that lost its connection.
// Nobody asked the agent to stop, so one whose output is protected works on.
var ErrCallerLeft = errors.New("the caller of the run went away")

type callerKey struct{}

// WithCaller marks a request's context whose own end means no more than that.
func WithCaller(request context.Context) context.Context {
	return context.WithValue(request, callerKey{}, request)
}

func callerLeft(ctx context.Context) bool {
	if errors.Is(context.Cause(ctx), ErrCallerLeft) {
		return true
	}
	caller, ok := ctx.Value(callerKey{}).(context.Context)
	return ok && caller.Err() != nil
}
