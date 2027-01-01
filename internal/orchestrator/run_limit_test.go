package orchestrator

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// limitedAgentContainer runs an agent past its limit. onStop sees each stop.
type limitedAgentContainer struct {
	*covContainer
	ended  atomic.Bool
	exit   int
	onStop func()
}

func (c *limitedAgentContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isStopProbe(covScript(cfg)) && c.onStop != nil {
		c.onStop()
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *limitedAgentContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		return !c.ended.Load(), c.exit, nil
	}
	return c.covContainer.ExecInspect(ctx, id)
}

// A person who stops the chat while the limit is ending it has stopped it.
func TestStopDuringTheEndByTimeLimitStaysAStop(t *testing.T) {
	bounded, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	ctx, stop := context.WithCancelCause(bounded)
	defer stop(nil)
	c := &limitedAgentContainer{covContainer: covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT"}), exit: 143}
	c.onStop = func() { stop(ws.ErrExplicitStopRequested); c.ended.Store(true) }
	state := newMemState()
	o := New(c, state, covQuietLogger())
	req := covRunReq()
	req.RunID, req.TimeoutSecs = "limit-and-stop", 1
	err := o.RunAgent(ctx, req, nil)
	var limit *RunOutputError
	if !errors.Is(err, ErrExecutionStopConfirmed) || errors.As(err, &limit) {
		t.Fatalf("not a stop: %v", err)
	}
	if got := covRunStatus(t, state, req.RunID); got != "cancelled" {
		t.Fatalf("run status %s", got)
	}
}

// When the end cannot be confirmed in time, the agent stays reserved until it
// is. That end is a failure, unless a person has asked for a stop meanwhile.
func TestUnconfirmedTimeLimitIsNoCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, status, origin string
		asked                bool
	}{
		{"nobody stopped it", "error", DetachedConfirmedGoneOrigin, false},
		{"stopped while it was held", "cancelled", ChatStopOrigin, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &limitedAgentContainer{covContainer: covNewRunContainer(covRunOpts{}), exit: 143} // no answer to the stop
			state := newMemState()
			o := New(c, state, covQuietLogger())
			o.SetDetachedExecMonitoring(time.Hour, time.Millisecond)
			req := covRunReq()
			req.RunID, req.TimeoutSecs = "limit-unconfirmed", 1
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			err := o.RunAgent(ctx, req, nil)
			var limit *RunOutputError
			if !errors.Is(err, ErrDetachedStillRunning) || !errors.As(err, &limit) || limit.Limit != time.Second || !limit.FinishedAt.IsZero() {
				t.Fatalf("limit not reported with the unconfirmed end: %v", err)
			}
			if _, held := o.detachedHoldRunID(req.AgentID); !held || covRunStatus(t, state, req.RunID) != "running" {
				t.Fatal("the agent was released without proof")
			}
			if tc.asked {
				if _, err := o.storeStopRequest(req.RunID, ChatStopOrigin); err != nil {
					t.Fatal(err)
				}
				o.stopRequests.request(req.RunID)
			}
			c.ended.Store(true)
			c.tmuxMu.Lock()
			c.tmuxStopOut = "ABSENT"
			c.tmuxMu.Unlock()
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				if _, held := o.detachedHoldRunID(req.AgentID); !held {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the confirmed end did not release the agent")
				}
			}
			if run := storedRun(t, state, req.RunID); run.Status != tc.status || run.StopOrigin != tc.origin || !run.StopJournalPending {
				t.Fatalf("recorded as %s/%s, want %s/%s", run.Status, run.StopOrigin, tc.status, tc.origin)
			}
		})
	}
}
