package orchestrator

import (
	"context"
)

type callerKey struct{}

// WithCaller marks a request's context whose own end means only that whoever
// waited for the run went away: a closed browser, a CLI that lost its
// connection. Nobody asked the agent to stop, so one whose output is protected
// works on. A routine is not such a caller: it reads as cancelled then, and its
// agent ends.
func WithCaller(request context.Context) context.Context {
	return context.WithValue(request, callerKey{}, request)
}

func callerLeft(ctx context.Context) bool {
	caller, ok := ctx.Value(callerKey{}).(context.Context)
	return ok && caller.Err() != nil
}
