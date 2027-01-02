//go:build linux

package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/ws"
)

func isLook(cfg provider.ExecConfig) bool {
	return strings.Contains(strings.Join(cfg.Cmd, " "), "crewship_left=NOTHING")
}

func (r *protectedCancelRun) holds(runID string) bool {
	r.o.detachedMu.Lock()
	defer r.o.detachedMu.Unlock()
	_, held := r.o.detached[runID]
	return held
}

// stopUnproven runs the agent and has a person stop it. The agent ends, but
// nothing confirms that.
func (r *protectedCancelRun) stopUnproven(t *testing.T) {
	t.Helper()
	r.p.stopUnproven = true
	r.o.protectedStopWait = 300 * time.Millisecond
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	r.req.OnExecStarted = func(string) { cancel(ws.ErrExplicitStopRequested) }
	if err := r.o.RunAgent(ctx, r.req, nil); !errors.Is(err, ErrHostCaptureUnconfirmed) {
		t.Fatalf("unproven stop returned %v", err)
	}
}

// A stop can end the agent and confirm nothing. The server settles the work of
// such a run once a look finds nothing of it, and its hold and its record have to
// take the same proof: the run read as cancelled while the agent refused every
// message until its crew was stopped. Anything less keeps the agent.
func TestProtectedHoldTakesTheProofThatSettlesItsRun(t *testing.T) {
	r := newProtectedCancelRun(t, "host-stop-unproven")
	var answer atomic.Value
	var looks, foreign atomic.Int64
	answer.Store("LEFT")
	r.p.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if !isLook(cfg) {
			return nil, nil
		}
		looks.Add(1)
		if !strings.Contains(strings.Join(cfg.Cmd, " "), r.req.RunID) {
			foreign.Add(1)
		}
		if answer.Load() == "" {
			return nil, errors.New("container unreachable")
		}
		return covResult("look", answer.Load().(string)), nil
	}
	r.stopUnproven(t)
	// Another run of the same agent, as an issue beside the chat, is held too.
	other := r.req
	other.RunID, other.HostOutputDir = "other-run", r.o.hostOutputRoot
	if err := r.o.registerDetachedHold(&detachedHold{runID: other.RunID, containerID: other.ContainerID, agentSlug: other.AgentSlug, req: other, startedAt: time.Now(), release: func() { t.Error("the other run was released") }}, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	awaitRunAgentHostFixtureCompletion(t, r.completion, time.Now().Add(5*time.Second))
	var run RunState
	raw, err := r.o.state.Get(t.Context(), "agent_runs", r.req.RunID)
	if err == nil {
		err = json.Unmarshal(raw, &run)
	}
	var snapshot runoutput.Snapshot
	if err == nil {
		snapshot, err = r.o.ReadRetainedRunResult(t.Context(), run)
	}
	if err != nil || !snapshot.Complete || snapshot.Result.Reason == "exited" {
		t.Fatalf("result %+v, %v", snapshot.Result, err)
	}
	for _, unsure := range []string{"LEFT", "UNKNOWN", ""} {
		answer.Store(unsure)
		for before, deadline := looks.Load(), time.Now().Add(5*time.Second); looks.Load() < before+2; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("nobody looks whether the agent left anything (%q)", unsure)
			}
		}
		if !r.holds(r.req.RunID) {
			t.Fatalf("released although the look said %q", unsure)
		}
		if err := r.o.AcknowledgeRetainedRunResult(t.Context(), run, snapshot, "CANCELLED"); !errors.Is(err, ErrHostCaptureUnconfirmed) || r.status(t) != "running" {
			t.Fatalf("%q: record %s, %v", unsure, r.status(t), err)
		}
	}
	// What is left may work for hours: the looks become rare.
	before := looks.Load()
	time.Sleep(500 * time.Millisecond) // a hundred polls
	if n := looks.Load() - before; n > 10 {
		t.Fatalf("%d looks in half a second", n)
	}
	answer.Store("NOTHING")
	for deadline := time.Now().Add(10 * time.Second); r.holds(r.req.RunID); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the agent stays held although nothing of the run is left")
		}
	}
	if err := r.o.AcknowledgeRetainedRunResult(t.Context(), run, snapshot, "CANCELLED"); err != nil || r.status(t) != "cancelled" {
		t.Fatalf("record %s, %v", r.status(t), err)
	}
	time.Sleep(100 * time.Millisecond) // many polls of the other hold
	if !r.holds(other.RunID) || foreign.Load() != 0 {
		t.Fatalf("other run held=%v, looks for it=%d", r.holds(other.RunID), foreign.Load())
	}
}

// The agent itself still runs: no look is asked and nothing is released.
func TestProtectedHoldKeepsAnAgentAtWork(t *testing.T) {
	r := newProtectedCancelRun(t, "host-at-work-held")
	var looks atomic.Int64
	r.p.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if isLook(cfg) {
			looks.Add(1)
			return covResult("look", "NOTHING"), nil
		}
		return nil, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.req.OnExecStarted = func(string) { r.o.LeaveRuns(); cancel() }
	if err := r.o.RunAgent(ctx, r.req, nil); !errors.Is(err, ErrHostCaptureUnconfirmed) {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // many polls
	if !r.held() || looks.Load() != 0 {
		t.Fatalf("held=%v looks=%d", r.held(), looks.Load())
	}
}

// The looks become rare as well when the runtime has forgotten the ended exec.
func TestProtectedHoldLooksRarelyForAForgottenExec(t *testing.T) {
	r := newProtectedCancelRun(t, "host-stop-forgotten")
	r.p.execForgotten = true
	var answer atomic.Value
	var looks atomic.Int64
	answer.Store("UNKNOWN")
	r.p.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if !isLook(cfg) {
			return nil, nil
		}
		looks.Add(1)
		return covResult("look", answer.Load().(string)), nil
	}
	r.stopUnproven(t)
	before := looks.Load()
	time.Sleep(700 * time.Millisecond) // more than a hundred polls
	if n := looks.Load() - before; n == 0 || n > 12 || !r.holds(r.req.RunID) {
		t.Fatalf("%d looks, held=%v", n, r.holds(r.req.RunID))
	}
	answer.Store("NOTHING")
	for deadline := time.Now().Add(10 * time.Second); r.holds(r.req.RunID); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the agent stays held although nothing of the run is left")
		}
	}
}
