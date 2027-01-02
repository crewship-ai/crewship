package orchestrator

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
)

// endsAfterCreate ends the run's context as soon as its record is stored.
type endsAfterCreate struct {
	*bbolt.Provider
	end func()
}

func (s *endsAfterCreate) Set(ctx context.Context, bucket, key string, value []byte) error {
	err := s.Provider.Set(ctx, bucket, key, value)
	if bucket == "agent_runs" {
		s.end()
	}
	return err
}

// A run's context can end at any moment: before its start, in the middle of it
// and right after its last output. A record left at "running" makes its team
// report unfinished work for good. bbolt refuses a write with an ended context,
// which the in-memory state of other tests does not.
func TestRunWhoseContextEndedIsNotLeftRunning(t *testing.T) {
	for _, stream := range []string{"the agent answers", "the start is refused"} {
		// 0 ends it when the record is stored, n at the n-th call into the container.
		for n, last := 0, false; !last; n++ {
			t.Run(fmt.Sprintf("%s/%d", stream, n), func(t *testing.T) {
				state := openRunState(t, t.TempDir()+"/state.db")
				ctx, end := context.WithCancel(t.Context())
				defer end()
				c := covNewRunContainer(covRunOpts{stream: stream, tmuxStopOut: "ABSENT", tmuxAliveOut: "ABSENT"})
				var calls atomic.Int32
				called := func() bool {
					if int(calls.Add(1)) == n {
						end()
					}
					return ctx.Err() != nil && stream == "the start is refused"
				}
				route, inspect := c.route, c.inspect
				c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
					if called() && !isStopProbe(covScript(cfg)) {
						return nil, context.Canceled
					}
					return route(cfg)
				}
				c.inspect = func(id string) (bool, int, error) { called(); return inspect(id) }
				var store provider.StateProvider = state
				if n == 0 {
					store = &endsAfterCreate{Provider: state, end: end}
				}
				err := New(c, store, covQuietLogger()).RunAgent(ctx, covRunReq(), func(AgentEvent) {})
				if run := storedRun(t, state, covRunID); run.Status == "running" {
					t.Fatalf("the run ended (%v), but its record says it is running", err)
				}
				last = n > 0 && int(calls.Load()) < n
			})
			if t.Failed() || n > 60 {
				break
			}
		}
	}
}
