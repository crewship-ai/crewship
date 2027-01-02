package orchestrator

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ws"
)

func TestP3PrivatePostExecPanicRetainsUnconfirmedRuntimeAdmission(t *testing.T) {
	c := covNewRunContainer(covRunOpts{})
	inspect := c.inspect
	var created atomic.Bool
	c.inspect = func(id string) (bool, int, error) {
		if id == "agent-exec" {
			created.Store(true)
			panic("p3-private-unconfirmed-post-exec")
		}
		return inspect(id)
	}
	o := New(c, newMemState(), covQuietLogger())
	o.runSem = make(chan struct{}, 1)
	req := covRunReq().WithStrictContentPrivacy()
	err := o.RunAgent(t.Context(), req, nil)
	if !created.Load() || !errors.Is(err, ErrPrivateRunUnqualified) {
		t.Fatal("did not reach actual post-exec panic boundary", created.Load(), err)
	}
	// No provider stop or inspection established process death. A fixed opaque
	// error must not release this original runtime's admission/capacity.
	if len(o.runSem) != 1 {
		t.Fatal("unconfirmed process lost its runtime capacity")
	}
	if id, held := o.detachedHoldRunID(req.AgentID); !held || id != req.RunID {
		t.Fatal("unconfirmed process lost its admission fence")
	}
	release, admissionErr := o.acquireAgentAdmissionMode(t.Context(), req.AgentID, true)
	if admissionErr == nil {
		release()
		t.Fatal("a second runtime entered while original process was unconfirmed")
	}
}

func TestPrivateExecTerminalCodeRejectsCancellationAfterTheObserverGuard(t *testing.T) {
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	c := covNewRunContainer(covRunOpts{})
	inspect := c.inspect
	var attempts int
	c.inspect = func(id string) (bool, int, error) {
		if id == "agent-exec" {
			attempts++
			return false, 0, ctx.Err()
		}
		return inspect(id)
	}
	o := New(c, newMemState(), covQuietLogger())

	// The earlier observer guard saw a live context. Stop races with the
	// transition into the exact provider check.
	if ctx.Err() != nil {
		t.Fatal("observer ended before the guard")
	}
	stop(ws.ErrExplicitStopRequested)
	if _, err := o.privateExecTerminalCode(ctx, nil, "agent-exec", covQuietLogger()); !errors.Is(err, ErrPrivateRunUnqualified) || attempts != 1 {
		t.Fatalf("cancelled inspection supplied terminal proof: err=%v attempts=%d", err, attempts)
	}
}

func TestPrivateStopDuringExecInspectionRetainsCapacity(t *testing.T) {
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	c := covNewRunContainer(covRunOpts{stream: "{}\n"})
	inspect := c.inspect
	c.inspect = func(id string) (bool, int, error) {
		if id == "agent-exec" {
			stop(ws.ErrExplicitStopRequested)
			return true, -1, ctx.Err()
		}
		return inspect(id)
	}
	state := newMemState()
	o := New(c, state, covQuietLogger())
	o.runSem = make(chan struct{}, 1)
	o.SetDetachedExecMonitoring(time.Millisecond, time.Hour)
	req := covRunReq().WithStrictContentPrivacy()
	req.RunID = "private-late-stop"
	req.OnExecTerminal = func(code int) { t.Errorf("unverified terminal result: %d", code) }

	err := o.RunAgent(ctx, req, nil)
	o.detachedMu.Lock()
	hold := o.detached[req.RunID]
	o.detachedMu.Unlock()
	if hold != nil {
		t.Cleanup(func() { o.closeDetachedHold(hold, true) }) // no real process was launched
	}
	if !errors.Is(context.Cause(ctx), ws.ErrExplicitStopRequested) ||
		!errors.Is(err, ErrPrivateRunUnqualified) || hold == nil || len(o.runSem) != 1 {
		t.Fatalf("unconfirmed private execution lost custody: err=%v hold=%v slots=%d", err, hold != nil, len(o.runSem))
	}
	if got := covRunStatus(t, state, req.RunID); got != "running" {
		t.Fatalf("unverified exec settled as %s", got)
	}
}
