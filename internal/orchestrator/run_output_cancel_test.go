//go:build linux

package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/ws"
)

// protectedCancelRun is one run of the real detached capture whose agent works
// until somebody stops its exact exec.
type protectedCancelRun struct {
	o          *Orchestrator
	p          *runAgentHostProvider
	req        AgentRunRequest
	stopPath   string
	completion string
}

func newProtectedCancelRun(t *testing.T, id string) *protectedCancelRun {
	t.Helper()
	requireProtectedHostTestUID(t)
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	outputRoot := runAgentHostOutputRoot(t)
	r := &protectedCancelRun{stopPath: filepath.Join(t.TempDir(), "stop-exact-exec"), completion: filepath.Join(t.TempDir(), "complete")}
	r.p = &runAgentHostProvider{covContainer: covNewRunContainer(covRunOpts{}), stopPath: r.stopPath, completionPath: r.completion, providerStopReceipt: true}
	r.o = New(r.p, state, covQuietLogger())
	r.o.ipcToken = "fixture-key"
	r.o.SetHostOutputRoot(outputRoot)
	r.o.detachedPollInterval = 5 * time.Millisecond
	r.req = covRunReq()
	r.req.RunID = id
	t.Cleanup(func() {
		_ = os.WriteFile(r.stopPath, []byte("cleanup"), 0600)
		awaitRunAgentHostFixtureCompletion(t, r.completion, time.Now().Add(10*time.Second))
	})
	return r
}

func (r *protectedCancelRun) stopped() bool {
	_, err := os.Stat(r.stopPath)
	return err == nil
}

func (r *protectedCancelRun) held() bool {
	_, held := r.o.detachedHoldRunID(r.req.AgentID)
	return held
}

func (r *protectedCancelRun) status(t *testing.T) string {
	t.Helper()
	raw, err := r.o.state.Get(t.Context(), "agent_runs", r.req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var run RunState
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	return run.Status
}

// A cancelled routine step ends the run's context and
// says nothing else. The agent must not work on behind a run that reads as cancelled.
func TestHostRunAgentCancelStopsTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails int64
	}{{"at once", 0}, {"after refused attempts", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newProtectedCancelRun(t, "host-cancelled")
			r.p.stopsToFail.Store(tc.fails)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r.req.OnExecStarted = func(string) { cancel() }
			var exits []int
			r.req.OnExecTerminal = func(code int) { exits = append(exits, code) }
			err := r.o.RunAgent(ctx, r.req, nil)
			if !r.stopped() {
				t.Fatalf("the agent works on after the cancellation: %v", err)
			}
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrHostCaptureUnconfirmed) || errors.Is(err, ErrExecutionStopConfirmed) {
				t.Fatalf("cancelled run returned %v", err)
			}
			if r.held() || r.status(t) != "cancelled" || len(exits) != 1 || exits[0] != 143 {
				t.Fatalf("held=%v status=%s exits=%v", r.held(), r.status(t), exits)
			}
		})
	}
}

// The capture helper ends a run at its limit with one attempt. When that one
// fails, the server has to end the agent.
func TestHostRunAgentLimitStopsTheAgent(t *testing.T) {
	r := newProtectedCancelRun(t, "host-limit")
	r.p.helperStopFails = true
	r.p.stopsToFail.Store(2)
	r.req.TimeoutSecs = 2
	err := r.o.RunAgent(t.Context(), r.req, nil)
	if !r.stopped() {
		t.Fatalf("the agent works on after its limit: %v", err)
	}
	var limit *RunOutputError
	if !errors.As(err, &limit) || limit.DeadlineSource != RunDeadlineAgent || errors.Is(err, ErrHostCaptureUnconfirmed) {
		t.Fatalf("run at its limit returned %v", err)
	}
	if r.held() || r.status(t) != "error" {
		t.Fatalf("held=%v status=%s", r.held(), r.status(t))
	}
}

// The helper's limit runs from before the container is prepared, so it is the
// helper that ends the agent, and the server sees only the end of the output.
func TestHostRunAgentLimitOfTheHelperIsTheRunsLimit(t *testing.T) {
	r := newProtectedCancelRun(t, "host-helper-limit")
	r.p.prepareDelay = 200 * time.Millisecond
	r.req.TimeoutSecs = 2
	var exits []int
	r.req.OnExecTerminal = func(code int) { exits = append(exits, code) }
	err := r.o.RunAgent(t.Context(), r.req, nil)
	if !r.stopped() {
		t.Fatalf("the helper did not end the agent: %v", err)
	}
	var limit *RunOutputError
	if !errors.As(err, &limit) || limit.Reason != RunOutputDeadline || limit.DeadlineSource != RunDeadlineAgent || errors.Is(err, ErrHostCaptureUnconfirmed) || !strings.Contains(err.Error(), "limit 2 s") {
		t.Fatalf("run ended by its helper at the limit returned %v", err)
	}
	if r.held() || r.status(t) != "error" || len(exits) != 1 {
		t.Fatalf("held=%v status=%s exits=%v", r.held(), r.status(t), exits)
	}
}

// The helper also ends an agent whose output it cannot keep any more. The run
// stayed open then, and its chat blocked, although the end was confirmed.
func TestHostRunAgentEndedForItsOutputIsSettled(t *testing.T) {
	for _, tc := range []struct{ output, reason, text string }{
		{"floods", RunOutputLimit, "64 MB"},
		{"breaks", RunOutputCapture, "could not be recorded"},
	} {
		t.Run(tc.output, func(t *testing.T) {
			r := newProtectedCancelRun(t, "host-output-"+tc.output)
			r.p.output = tc.output
			r.req.TimeoutSecs = 300 // a slow disk needs most of a minute for 64 MB
			var exits []int
			r.req.OnExecTerminal = func(code int) { exits = append(exits, code) }
			var text strings.Builder
			err := r.o.RunAgent(t.Context(), r.req, func(e AgentEvent) {
				if e.Type == "text" {
					text.WriteString(e.Content)
				}
			})
			var output *RunOutputError
			if !errors.As(err, &output) || output.Reason != tc.reason || output.FinishedAt.IsZero() || errors.Is(err, ErrHostCaptureUnconfirmed) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("run ended by its helper returned %v", err)
			}
			if !r.stopped() || r.held() || r.status(t) != "error" || len(exits) != 1 || text.String() != "working" {
				t.Fatalf("stopped=%v held=%v status=%s exits=%v text=%d %.80q", r.stopped(), r.held(), r.status(t), exits, text.Len(), text.String())
			}
		})
	}
}

// lateStopContext lets a person's stop arrive just when RunAgent, which has
// already seen that the helper ended the agent, asks who stopped the run.
type lateStopContext struct {
	context.Context
	stop  func()
	ended func() bool
}

func (c lateStopContext) Value(key any) any {
	if c.ended() {
		pcs := make([]uintptr, 32)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
		for more := true; more; {
			var frame runtime.Frame
			if frame, more = frames.Next(); strings.HasSuffix(frame.Function, ".explicitStopCaused") {
				c.stop()
				break
			}
		}
	}
	return c.Context.Value(key)
}

// Whoever pressed Stop is told that the agent has stopped, also when the helper
// was ending it at that very moment.
func TestHostRunAgentStopBesideTheHelpersEndIsConfirmed(t *testing.T) {
	r := newProtectedCancelRun(t, "host-stop-beside-end")
	r.p.output = "breaks"
	inner, person := ws.NewRunStop(t.Context())
	defer person.End()
	var once atomic.Bool
	stop := func() {
		if once.CompareAndSwap(false, true) {
			if err := person.Request(); err != nil {
				t.Error(err)
			}
		}
	}
	err := r.o.RunAgent(lateStopContext{inner, stop, r.stopped}, r.req, nil)
	if !ws.StopRequested(inner) {
		t.Fatalf("the stop never came: %v", err)
	}
	if !errors.Is(err, ErrExecutionStopConfirmed) || r.held() || r.status(t) != "cancelled" {
		t.Fatalf("held=%v status=%s %v", r.held(), r.status(t), err)
	}
}

// A server that goes down leaves the agent at work for the next one. A caller
// that lost its connection did not ask for a stop either.
func TestHostRunAgentLeavesTheAgentAtWork(t *testing.T) {
	for _, who := range []string{"server", "request"} {
		t.Run(who, func(t *testing.T) {
			r := newProtectedCancelRun(t, "host-left-at-work")
			request, leave := context.WithCancelCause(t.Context())
			defer leave(nil)
			ctx := request
			r.req.OnExecStarted = func(string) { leave(nil) }
			switch who {
			case "server":
				r.req.OnExecStarted = func(string) { r.o.LeaveRuns(); leave(nil) }
			case "request":
				ctx = WithCaller(request)
			}
			if err := r.o.RunAgent(ctx, r.req, nil); !errors.Is(err, ErrHostCaptureUnconfirmed) || errors.Is(err, ErrStopNotConfirmed) {
				t.Fatalf("run returned %v", err)
			}
			time.Sleep(200 * time.Millisecond) // many polls of its hold
			if r.stopped() || !r.held() || r.status(t) != "running" {
				t.Fatalf("stopped=%v held=%v status=%s", r.stopped(), r.held(), r.status(t))
			}
		})
	}
}

// Somebody who cancels the run while its caller still waits does ask for one.
func TestHostRunAgentCancelBesideItsCallerStopsTheAgent(t *testing.T) {
	r := newProtectedCancelRun(t, "host-cancel-beside-caller")
	ctx, cancel := context.WithCancel(WithCaller(t.Context()))
	defer cancel()
	r.req.OnExecStarted = func(string) { cancel() }
	if err := r.o.RunAgent(ctx, r.req, nil); !r.stopped() || !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped=%v %v", r.stopped(), err)
	}
}

// A stop nobody could confirm keeps the agent taken, and is tried again.
func TestHostRunAgentUnconfirmedCancelIsRepeated(t *testing.T) {
	r := newProtectedCancelRun(t, "host-cancel-unconfirmed")
	r.p.stopsToFail.Store(1 << 30)
	r.o.protectedStopWait = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.req.OnExecStarted = func(string) { cancel() }
	err := r.o.RunAgent(ctx, r.req, nil)
	if !errors.Is(err, ErrHostCaptureUnconfirmed) || !errors.Is(err, ErrStopNotConfirmed) {
		t.Fatalf("unconfirmed stop returned %v", err)
	}
	if r.stopped() || !r.held() || r.status(t) != "running" {
		t.Fatalf("stopped=%v held=%v status=%s", r.stopped(), r.held(), r.status(t))
	}
	r.p.stopsToFail.Store(0)
	deadline := time.Now().Add(5 * time.Second)
	for r.held() {
		if time.Now().After(deadline) {
			t.Fatalf("the agent was never stopped: stopped=%v", r.stopped())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !r.stopped() {
		t.Fatal("the agent was released while it works")
	}
}

// An agent that had finished before the stop reached it keeps its result.
func TestHostRunAgentCancelKeepsAFinishedResult(t *testing.T) {
	r := newProtectedCancelRun(t, "host-cancel-finished")
	r.p.stopPath, r.p.delay = "", true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.req.OnExecStarted = func(string) { cancel() }
	if err := r.o.RunAgent(ctx, r.req, nil); !errors.Is(err, ErrHostCaptureUnconfirmed) || errors.Is(err, ErrStopNotConfirmed) {
		t.Fatalf("finished run returned %v", err)
	}
	raw, err := r.o.state.Get(t.Context(), "agent_runs", r.req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var run RunState
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	awaitRunAgentHostFixtureCompletion(t, r.completion, time.Now().Add(5*time.Second))
	snapshot, err := r.o.ReadRetainedRunResult(t.Context(), run)
	if err != nil || !snapshot.Complete || snapshot.Result.Reason != "exited" || snapshot.Result.ExitCode != 0 {
		t.Fatalf("result=%+v %v", snapshot, err)
	}
	if err := r.o.AcknowledgeRetainedRunResult(t.Context(), run, snapshot); err != nil {
		t.Fatal(err)
	}
	if got := r.status(t); got != "completed" {
		t.Fatalf("finished run stored as %s", got)
	}
}

// A server that goes down before it could confirm the end leaves that to the
// next one. What had finished by then is not touched.
func TestHostRunAgentNextServerEndsAnUnconfirmedCancel(t *testing.T) {
	r := newProtectedCancelRun(t, "host-cancel-over-restart")
	r.p.stopsToFail.Store(1 << 30)
	r.o.protectedStopWait = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.req.OnExecStarted = func(string) { cancel() }
	if err := r.o.RunAgent(ctx, r.req, nil); !errors.Is(err, ErrStopNotConfirmed) {
		t.Fatalf("unconfirmed stop returned %v", err)
	}
	r.o.LeaveRuns()
	r.p.stopsToFail.Store(0)
	time.Sleep(100 * time.Millisecond)
	if r.stopped() {
		t.Fatal("the leaving server stopped the agent")
	}
	next := New(r.p, r.o.state, covQuietLogger())
	next.ipcToken = r.o.ipcToken
	next.SetHostOutputRoot(r.o.hostOutputRoot)
	if asked, err := next.EndOverdueProtectedRun(t.Context(), r.req.RunID); !asked || err != nil && !r.stopped() {
		t.Fatalf("asked=%v %v", asked, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		asked, err := next.EndOverdueProtectedRun(t.Context(), r.req.RunID)
		if !asked && err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never ended: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !r.stopped() {
		t.Fatal("the agent works on")
	}
}

// Nobody asks a recovered run to end that may go on.
func TestHostRunAgentNextServerLeavesTheRestAtWork(t *testing.T) {
	r := newProtectedCancelRun(t, "host-goes-on")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.req.OnExecStarted = func(string) { r.o.LeaveRuns(); cancel() }
	if err := r.o.RunAgent(ctx, r.req, nil); !errors.Is(err, ErrHostCaptureUnconfirmed) {
		t.Fatal(err)
	}
	next := New(r.p, r.o.state, covQuietLogger())
	next.ipcToken = r.o.ipcToken
	next.SetHostOutputRoot(r.o.hostOutputRoot)
	if asked, err := next.EndOverdueProtectedRun(t.Context(), r.req.RunID); asked || err != nil || r.stopped() {
		t.Fatalf("asked=%v stopped=%v %v", asked, r.stopped(), err)
	}
}

// A caller whose own time is over names that limit, and no cancellation.
func TestHostRunAgentCallersLimitIsNamed(t *testing.T) {
	r := newProtectedCancelRun(t, "host-callers-limit")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := r.o.RunAgent(ctx, r.req, nil)
	var limit *RunOutputError
	if !errors.As(err, &limit) || limit.Reason != RunOutputDeadline || !strings.Contains(err.Error(), "limit 2 s") || strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("returned %v", err)
	}
	if !r.stopped() || r.held() || r.status(t) != "error" {
		t.Fatalf("stopped=%v held=%v status=%s", r.stopped(), r.held(), r.status(t))
	}
}

// A person's stop that fails is settled later, from the record. Why it failed is
// known only now, and the log said nothing of it.
func TestHostRunAgentUnconfirmedStopSaysWhy(t *testing.T) {
	r := newProtectedCancelRun(t, "host-stop-why")
	r.o.protectedStopWait = 300 * time.Millisecond
	r.p.stopsToFail.Store(1000)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r.req.OnExecStarted = func(string) { cancel(ws.ErrExplicitStopRequested) }
	err := r.o.RunAgent(ctx, r.req, nil)
	if !errors.Is(err, ErrHostCaptureUnconfirmed) || !strings.Contains(err.Error(), "the runtime did not take the stop") {
		t.Fatalf("the reason is lost: %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, ErrStopNotConfirmed) {
		t.Fatalf("the reason changed what the run's end means: %v", err)
	}
	if !r.held() {
		t.Fatal("an unconfirmed stop freed the agent")
	}
}
