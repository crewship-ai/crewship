package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// lateContainer refuses every signal. Its runtime call fails unless works is
// set, the agent ends when gone is set, and no exec record is left then.
type lateContainer struct {
	*covContainer
	gone, works, left atomic.Bool
	calls             atomic.Int32
}

func (c *lateContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isLeftoverLook(cfg) {
		if c.gone.Load() && !c.left.Load() {
			return covResult("look", "NOTHING"), nil
		}
		return covResult("look", "LEFT"), nil
	}
	if isStopProbe(covScript(cfg)) {
		switch {
		case c.gone.Load() && c.left.Load():
			return covResult("stop", "TREE 9:90\nDIRECT\nDENIED\nPRESENT"), nil
		case c.gone.Load():
			return covResult("stop", "DIRECT\nABSENT"), nil
		}
		return covResult("stop", "TREE 7:70\nDIRECT\nDENIED\nROOT\nPRESENT"), nil
	}
	if strings.Contains(covScript(cfg), "crewship_tree()") { // looks, signals nothing
		switch {
		case c.gone.Load() && c.left.Load():
			return covResult("look", "TREE 9:90\nDIRECT\nPRESENT"), nil
		case c.gone.Load():
			return covResult("look", "DIRECT\nABSENT"), nil
		}
		return covResult("look", "TREE 7:70\nDIRECT\nROOT\nPRESENT"), nil
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *lateContainer) EndExec(context.Context, string, string) error {
	c.calls.Add(1)
	if c.works.Load() {
		c.gone.Store(true)
		return nil
	}
	return errors.New("HTTP 500")
}

func (c *lateContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id != "agent-exec" {
		return c.covContainer.ExecInspect(ctx, id)
	}
	if c.gone.Load() {
		return false, -1, fmt.Errorf("exec inspect: %w", cerrdefs.ErrNotFound)
	}
	return true, -1, nil
}

// isLeftoverLook recognises the look for what a stopped run left running.
func isLeftoverLook(cfg provider.ExecConfig) bool {
	return strings.Contains(strings.Join(cfg.Cmd, " "), "crewship_left=")
}

// The runtime's call fails, the agent ends a moment later and the runtime has
// no record of it: the agent has to be free again, by itself.
func TestHeldAgentIsFreedOnceItsProcessIsGone(t *testing.T) {
	c := &lateContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}
	state := newMemState()
	o := New(c, state, covQuietLogger())
	o.detachedPollInterval = 10 * time.Millisecond
	req := covRunReq()
	req.RunID, req.CLIAdapter = "held-late", "CLAUDE_CODE"
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	req.OnExecStarted = func(string) { stop(ws.ErrExplicitStopRequested) }
	err := o.RunAgent(ctx, req, nil)
	o.detachedMu.Lock()
	h := o.detached[req.RunID]
	o.detachedMu.Unlock()
	if h == nil {
		t.Fatalf("no hold: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, held := o.detachedHoldRunID(req.AgentID); !held {
		t.Fatal("the agent was freed while its process lives")
	}
	c.gone.Store(true)
	select {
	case <-h.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the process is gone, the hold is not")
	}
	if got := covRunStatus(t, state, req.RunID); got != "error" {
		t.Fatalf("an end no stop is known to have caused is recorded as %s", got)
	}
	if _, kept := o.stopEscalations.Load(req.RunID); kept {
		t.Fatal("the stop of an ended run is still remembered")
	}
}

// The stop of the agent takes the same way as the stop of its chat.
func TestAgentStopEndsARefusedRunThroughTheRuntime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		works, left bool
		adapter     string
		want        AgentStopOutcome
		wantErr     error
	}{
		{"ended", true, false, "CLAUDE_CODE", AgentStopStopped, nil},
		{"a command stays", true, true, "CLAUDE_CODE", AgentStopCommandMayFinish, nil},
		{"the runtime fails", false, false, "CLAUDE_CODE", "", ErrStopRefused},
		{"not verified", true, false, "GEMINI_CLI", "", ErrStopUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &lateContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}
			c.works.Store(tc.works)
			c.left.Store(tc.left)
			state := newMemState()
			o := New(c, state, covQuietLogger())
			o.detachedPollInterval = 10 * time.Millisecond
			req := covRunReq()
			req.RunID, req.CLIAdapter = "agent-page", tc.adapter
			started, ended := make(chan struct{}), make(chan error, 1)
			req.OnExecStarted = func(string) { close(started) }
			go func() { ended <- o.RunAgent(t.Context(), req, nil) }()
			<-started
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out, err := o.StopAgentOutcome(ctx, req.AgentID)
			if out != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("answered %q, %v; want %q, %v", out, err, tc.want, tc.wantErr)
			}
			<-ended
			want := "cancelled"
			if tc.wantErr != nil {
				want = "running"
			}
			if got := covRunStatus(t, state, req.RunID); got != want {
				t.Fatalf("recorded %s, want %s", got, want)
			}
			// Let the hold end inside the test.
			c.gone.Store(true)
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, held := o.detachedHoldRunID(req.AgentID); !held {
					break
				} else if time.Now().After(deadline) {
					t.Fatal("still held")
				}
			}
		})
	}
}

// After a restart: what a stop did not end is not recorded as stopped, and what
// the ended agent leaves behind is told.
func TestAgentStopOfARecoveredRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		answers    []string
		want       AgentStopOutcome
		wantStatus string
		wantLeft   bool
	}{
		{"it had ended", []string{"DIRECT\nABSENT"}, AgentStopStopped, "error", false},
		{"it was ended", []string{"DIRECT\nSENT\nROOT\nPRESENT", "DIRECT\nABSENT"}, AgentStopStopped, "cancelled", false},
		{"a command stays", []string{"DIRECT\nSENT\nROOT\nPRESENT", "TREE 9:90\nDIRECT\nDENIED\nPRESENT"}, AgentStopCommandMayFinish, "cancelled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			state := newMemState()
			o := New(&mockContainer{execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if isLeftoverLook(cfg) {
					return covResult("look", "NOTHING"), nil
				}
				answer := tc.answers[min(n, len(tc.answers)-1)]
				n++
				return covResult("stop", answer), nil
			}}, state, covQuietLogger())
			raw, _ := json.Marshal(RunState{ID: "recovered", AgentID: "a1", AgentSlug: "eva", ContainerID: "c", Status: "running"})
			if err := state.Set(t.Context(), "agent_runs", "recovered", raw); err != nil {
				t.Fatal(err)
			}
			out, err := o.StopAgentOutcome(t.Context(), "a1")
			if out != tc.want || err != nil {
				t.Fatalf("answered %q, %v", out, err)
			}
			raw, _ = state.Get(t.Context(), "agent_runs", "recovered")
			var got RunState
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.wantStatus || got.CommandMayFinish != tc.wantLeft {
				t.Fatalf("recorded %s, command may finish = %v", got.Status, got.CommandMayFinish)
			}
		})
	}
}

// obeyingContainer lets the stop through; its agent ends with code.
type obeyingContainer struct {
	*covContainer
	code int
	sent atomic.Bool
}

func (c *obeyingContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isStopProbe(covScript(cfg)) {
		if c.sent.Swap(true) {
			return covResult("stop", "DIRECT\nABSENT"), nil
		}
		return covResult("stop", "TREE 7:70\nDIRECT\nSENT\nROOT\nPRESENT"), nil
	}
	if isLeftoverLook(cfg) {
		return covResult("look", "NOTHING"), nil
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *obeyingContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id != "agent-exec" {
		return c.covContainer.ExecInspect(ctx, id)
	}
	return !c.sent.Load(), c.code, nil
}

// Codex exits with 1 whenever it is stopped. A delivered stop makes that a stop,
// not an error, for the chat's stop and the agent's alike.
func TestDeliveredStopWithAnOrdinaryExitCode(t *testing.T) {
	for _, page := range []string{"chat", "agent"} {
		t.Run(page, func(t *testing.T) {
			c := &obeyingContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"}), code: 1}
			state := newMemState()
			o := New(c, state, covQuietLogger())
			req := covRunReq()
			req.RunID, req.CLIAdapter = "codex-stop", "CODEX_CLI"
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			started, ended := make(chan struct{}), make(chan error, 1)
			req.OnExecStarted = func(string) { close(started) }
			go func() { ended <- o.RunAgent(ctx, req, nil) }()
			<-started
			if page == "chat" {
				stop(ws.ErrExplicitStopRequested)
			} else if out, err := o.StopAgentOutcome(ctx, req.AgentID); out != AgentStopStopped || err != nil {
				t.Fatalf("answered %q, %v", out, err)
			}
			err := <-ended
			want := ErrExecutionStopConfirmed
			if page == "agent" {
				want = ErrAgentStopped
			}
			if !errors.Is(err, want) || errors.Is(err, ErrExecutionStopConfirmed) != (page == "chat") {
				t.Fatalf("ended with %v", err)
			}
			if got := covRunStatus(t, state, req.RunID); got != "cancelled" {
				t.Fatalf("recorded %s", got)
			}
		})
	}
}
