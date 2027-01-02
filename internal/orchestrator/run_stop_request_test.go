package orchestrator

import (
	"context"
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

func isStopProbe(script string) bool {
	return strings.Contains(script, "kill -INT \"${crewship_p") || strings.Contains(script, "kill -TERM \"${crewship_p") || strings.Contains(script, "kill -KILL \"${crewship_p")
}

// livingAgentContainer runs an agent that answers the first stop attempts as
// alive and ends with exit only when gate is closed.
type livingAgentContainer struct {
	*covContainer
	gate chan struct{}
	exit int
}

func (c *livingAgentContainer) gone() bool {
	select {
	case <-c.gate:
		return true
	default:
		return false
	}
}

func (c *livingAgentContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isStopProbe(covScript(cfg)) {
		if c.gone() {
			return covResult("tmux-stop", "ABSENT"), nil
		}
		return covResult("tmux-stop", "SENT\nROOT\nPRESENT"), nil
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *livingAgentContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id != "agent-exec" {
		return c.covContainer.ExecInspect(ctx, id)
	}
	if !c.gone() {
		return true, -1, nil
	}
	return false, c.exit, nil
}

// The request is known while the process still runs, and the stop is confirmed
// by the proven end of the process, whatever code that end left behind.
func TestStopIsKnownBeforeTheProcessEndsAndConfirmedAfterIt(t *testing.T) {
	for _, exit := range []int{0, -1, 1, 129, 143} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			c := &livingAgentContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"}), gate: make(chan struct{}), exit: exit}
			state := newMemState()
			o := New(c, state, covQuietLogger())
			req := covRunReq()
			req.RunID = "stop-living" + strings.ReplaceAll(fmt.Sprint(exit), "-", "_")
			var observed []int
			req.OnExecTerminal = func(code int) { observed = append(observed, code) }
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			req.OnExecStarted = func(string) {
				if stopAsked(o, req.RunID) {
					t.Error("a stop is known before anybody asked")
				}
				stop(ws.ErrExplicitStopRequested)
			}
			ended := make(chan error, 1)
			go func() { ended <- o.RunAgent(ctx, req, nil) }()
			select {
			case <-o.RunStopRequested(req.RunID):
			case err := <-ended:
				t.Fatalf("the run ended before the stop was known: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("the stop is not known while the process runs")
			}
			time.Sleep(150 * time.Millisecond) // at least one attempt finds it alive
			close(c.gate)
			if err := <-ended; !errors.Is(err, ErrExecutionStopConfirmed) {
				t.Fatalf("exit %d after the stop is not confirmed: %v", exit, err)
			}
			if got := covRunStatus(t, state, req.RunID); got != "cancelled" {
				t.Fatalf("exit %d recorded %s", exit, got)
			}
			if len(observed) != 1 || observed[0] != exit {
				t.Fatalf("observed exits %v, want the real %d", observed, exit)
			}
		})
	}
}

// Podman reports -1 once the client of an exec has let go of it. Only a person's
// stop turns that into a cancellation.
func TestUnknownExitCodeIsAStopOnlyWhenAPersonAsked(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(context.CancelCauseFunc)
		want bool
	}{
		{"a person stops", func(c context.CancelCauseFunc) { c(ws.ErrExplicitStopRequested) }, true},
		{"the server ends", func(c context.CancelCauseFunc) { c(errors.New("shutdown")) }, false},
		{"nobody stops", func(context.CancelCauseFunc) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newMemState()
			o := New(covNewRunContainer(covRunOpts{stream: "{}\n", agentExit: -1, tmuxStopOut: "SENT\nABSENT"}), state, covQuietLogger())
			req := covRunReq()
			req.RunID = "unknown-exit"
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			req.OnExecStarted = func(string) { tc.stop(cancel) }
			err := o.RunAgent(ctx, req, nil)
			if errors.Is(err, ErrExecutionStopConfirmed) != tc.want || err == nil {
				t.Fatalf("confirmed=%v, want %v: %v", !tc.want, tc.want, err)
			}
			if got := covRunStatus(t, state, req.RunID); (got == "cancelled") != tc.want {
				t.Fatalf("recorded %s", got)
			}
			if stopAsked(o, req.RunID) != tc.want {
				t.Fatalf("stop request known = %v, want %v", !tc.want, tc.want)
			}
		})
	}
}

// refusingContainer refuses every signal from inside. Its runtime can end the
// exec itself, or not (endErr); the agent's command stays (left) or goes too.
type refusingContainer struct {
	*covContainer
	endErr error
	left   bool
	stays  bool // the runtime says ended, the process is there
	ended  []string

	signalled bool // after the runtime's call
}

func (c *refusingContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	script := covScript(cfg)
	signals := isStopProbe(script)
	if !signals && !strings.Contains(script, "crewship_tree()") {
		return c.covContainer.Exec(ctx, cfg)
	}
	switch {
	case len(c.ended) == 0 || c.endErr != nil:
		return covResult("stop", "TREE 7:70\nDENIED\nROOT\nPRESENT"), nil
	case signals:
		c.signalled = true
		return covResult("stop", "ABSENT"), nil
	case c.stays:
		return covResult("stop", "TREE 7:70\nROOT\nPRESENT"), nil
	case c.left:
		return covResult("stop", "TREE 9:90\nPRESENT"), nil
	default:
		return covResult("stop", "ABSENT"), nil
	}
}

func (c *refusingContainer) EndExec(_ context.Context, containerID, execID string) error {
	c.ended = append(c.ended, containerID+"/"+execID)
	return c.endErr
}

func (c *refusingContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		return len(c.ended) == 0 || c.endErr != nil, 0, nil
	}
	return c.covContainer.ExecInspect(ctx, id)
}

// Where the container refuses signals between its own processes, the runtime
// ends exactly this server's exec, and only a proven end is called one.
func TestRefusedStopEndsTheRunThroughTheRuntime(t *testing.T) {
	for _, tc := range []struct {
		name, adapter string
		endErr        error
		left, stays   bool
		wantState     string
		wantCalls     int
	}{
		{"the agent and its commands are gone", "CLAUDE_CODE", nil, false, false, "", 1},
		{"a command stays", "CLAUDE_CODE", nil, true, false, "", 1},
		{"the runtime says so, the process is there", "CLAUDE_CODE", nil, false, true, StopStateUnconfirmed, 1},
		{"the runtime fails", "CLAUDE_CODE", errors.New("HTTP 500"), false, false, StopStateUnconfirmed, 1},
		{"it had ended by itself", "CLAUDE_CODE", provider.ErrExecNotRunning, false, false, StopStateUnconfirmed, 1},
		{"the runtime cannot", "CLAUDE_CODE", errors.ErrUnsupported, false, false, StopStateUnsupported, 1},
		{"a CLI nobody measured", "GEMINI_CLI", nil, false, false, StopStateUnsupported, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &refusingContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"}), endErr: tc.endErr, left: tc.left, stays: tc.stays}
			wantStopped := tc.wantState == ""
			state := newMemState()
			o := New(c, state, covQuietLogger())
			o.detachedPollInterval = time.Hour
			req := covRunReq()
			req.RunID, req.CLIAdapter = "stop-refused", tc.adapter
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			req.OnExecStarted = func(string) { stop(ws.ErrExplicitStopRequested) }
			began := time.Now()
			err := o.RunAgent(ctx, req, nil)
			t.Cleanup(func() {
				o.detachedMu.Lock()
				h := o.detached[req.RunID]
				o.detachedMu.Unlock()
				if h != nil {
					o.closeDetachedHold(h, true)
				}
			})
			if took := time.Since(began); took > 5*time.Second {
				t.Fatalf("a refused stop was answered after %s", took)
			}
			if len(c.ended) != tc.wantCalls || (tc.wantCalls == 1 && c.ended[0] != req.ContainerID+"/agent-exec") {
				t.Fatalf("the runtime ended %v", c.ended)
			}
			if c.signalled {
				t.Fatal("the end was looked for with another signal")
			}
			if errors.Is(err, ErrExecutionStopConfirmed) != wantStopped {
				t.Fatalf("stopped=%v, want %v: %v", !wantStopped, wantStopped, err)
			}
			if errors.Is(err, ErrStoppedCommandMayFinish) != tc.left {
				t.Fatalf("a command may finish = %v, want %v: %v", !tc.left, tc.left, err)
			}
			wantStatus := "cancelled"
			if !wantStopped {
				wantStatus = "running"
				if errors.Is(err, ErrStopUnsupported) != (tc.wantState == StopStateUnsupported) || !errors.Is(err, ErrDetachedStillRunning) {
					t.Fatalf("a refused stop must say so: %v", err)
				}
			}
			if got := covRunStatus(t, state, req.RunID); got != wantStatus {
				t.Fatalf("recorded %s, want %s", got, wantStatus)
			}
			if got := o.RunStopState(req.RunID); got != tc.wantState {
				t.Fatalf("stop state %q, want %q", got, tc.wantState)
			}
		})
	}
}

// endingContainer refuses the stop, then its agent finishes by itself.
type endingContainer struct {
	*covContainer
	gate chan struct{}
}

func (c *endingContainer) gone() bool {
	select {
	case <-c.gate:
		return true
	default:
		return false
	}
}

func (c *endingContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isStopProbe(covScript(cfg)) {
		if c.gone() {
			return covResult("stop", "ABSENT"), nil
		}
		return covResult("stop", "DENIED\nROOT\nPRESENT"), nil
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *endingContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		return !c.gone(), 0, nil
	}
	return c.covContainer.ExecInspect(ctx, id)
}

// The end of a run whose stop never got through is its own end, seen by the
// watcher or by the next stop.
func TestNaturalEndAfterARefusedStopIsNotAStop(t *testing.T) {
	for _, by := range []string{"watcher", "next stop"} {
		t.Run(by, func(t *testing.T) {
			c := &endingContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"}), gate: make(chan struct{})}
			state := newMemState()
			o := New(c, state, covQuietLogger())
			o.detachedPollInterval = time.Hour
			if by == "watcher" {
				o.detachedPollInterval = 10 * time.Millisecond
			}
			req := covRunReq()
			req.RunID = "natural-end"
			ctx, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			req.OnExecStarted = func(string) { stop(ws.ErrExplicitStopRequested) }
			if err := o.RunAgent(ctx, req, nil); !errors.Is(err, ErrStopRefused) {
				t.Fatalf("the stop was not refused: %v", err)
			}
			o.detachedMu.Lock()
			h := o.detached[req.RunID]
			o.detachedMu.Unlock()
			if h == nil {
				t.Fatal("nobody watches the run")
			}
			if by == "next stop" {
				t.Cleanup(func() { o.closeDetachedHold(h, true) })
				if err := o.StopRecoveredChatRun(t.Context(), req.RunID); !errors.Is(err, ErrStopRefused) {
					t.Fatalf("the second stop: %v", err)
				}
			}
			close(c.gate)
			if by == "next stop" {
				if err := o.StopRecoveredChatRun(t.Context(), req.RunID); !errors.Is(err, ErrRunEndedUnstopped) {
					t.Fatalf("a natural end was reported as %v", err)
				}
			} else {
				select {
				case <-h.done:
				case <-time.After(5 * time.Second):
					t.Fatal("the watcher did not see the end")
				}
			}
			if got := covRunStatus(t, state, req.RunID); got != "error" {
				t.Fatalf("a natural end was recorded as %s", got)
			}
		})
	}
}

// lostExecContainer has lost the exec's record. Its agent's process says for
// itself whether it is there.
type lostExecContainer struct {
	*covContainer
	alive atomic.Bool
}

func (c *lostExecContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if strings.Contains(covScript(cfg), "/tmp/crewship-direct-") && !strings.Contains(covScript(cfg), "crewship-direct ") {
		return covResult("probe", map[bool]string{true: "PRESENT", false: "ABSENT"}[c.alive.Load()]), nil
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *lostExecContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		return false, -1, fmt.Errorf("exec inspect: %w", cerrdefs.ErrNotFound)
	}
	return c.covContainer.ExecInspect(ctx, id)
}

func TestLostExecRecordKeepsAWorkingAgent(t *testing.T) {
	c := &lostExecContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}
	c.alive.Store(true)
	state := newMemState()
	o := New(c, state, covQuietLogger())
	o.detachedPollInterval = 10 * time.Millisecond
	req := covRunReq()
	req.RunID = "lost-exec"
	if err := o.RunAgent(t.Context(), req, nil); !errors.Is(err, ErrDetachedStillRunning) {
		t.Fatalf("a working agent was let go: %v", err)
	}
	if got := covRunStatus(t, state, req.RunID); got != "running" {
		t.Fatalf("a working agent is recorded as %s", got)
	}
	o.detachedMu.Lock()
	h := o.detached[req.RunID]
	o.detachedMu.Unlock()
	if h == nil {
		t.Fatal("nobody holds the working agent")
	}
	time.Sleep(50 * time.Millisecond)
	select {
	case <-h.done:
		t.Fatal("the hold ended before the process")
	default:
	}
	c.alive.Store(false)
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the end of the process did not free the agent")
	}
}

// A held agent is free once its own process ends, although a command it left
// behind cannot be signalled and the exec's record is long gone.
func TestHeldRunEndsWithItsAgentNotWithACommand(t *testing.T) {
	o := New(&leftCommandContainer{covContainer: covNewRunContainer(covRunOpts{})}, newMemState(), covQuietLogger())
	location := RunLocation{ContainerID: "c", AgentSlug: "eva", RunID: "left-command"}
	o.noteRunCommand(location.RunID, directRunCommand(location.RunID, []string{"claude"}))
	stopped, code, err := o.legacyRunStoppedOnce(t.Context(), location, "agent-exec")
	if !stopped || code != -1 || err != nil {
		t.Fatalf("stopped=%v code=%d err=%v", stopped, code, err)
	}
	if !o.StopLeftCommands(location.RunID) {
		t.Fatal("nobody learns that the command may still finish")
	}
	o.noteRunCommand(location.RunID, []string{"tmux"})
	if stopped, _, err := o.legacyRunStoppedOnce(t.Context(), location, "agent-exec"); stopped || err == nil {
		t.Fatalf("a terminal client without a record proves nothing: stopped=%v err=%v", stopped, err)
	}
}

type leftCommandContainer struct{ *covContainer }

func (c *leftCommandContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isStopProbe(covScript(cfg)) {
		return covResult("stop", "TREE 9:90\nDENIED\nPRESENT"), nil
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *leftCommandContainer) ExecInspect(context.Context, string) (bool, int, error) {
	return false, -1, fmt.Errorf("exec inspect: %w", cerrdefs.ErrNotFound)
}

// Every stop reaches the pane's own process group, not only a tmux client's
// idea of a session.
func TestStopSignalsThePaneGroupOfEveryAdapter(t *testing.T) {
	var script string
	o := New(&mockContainer{execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		script = strings.Join(cfg.Cmd, " ")
		return covResult("stop", "PRESENT"), nil
	}}, newMemState(), covQuietLogger())
	if _, err := o.StopRunAt(t.Context(), RunLocation{ContainerID: "c", AgentSlug: "eva", RunID: "run-1"}); err != nil {
		t.Fatal(err)
	}
	pane := strings.Index(script, "if [ -f '"+tmuxPaneIdentityFile("eva", "run-1")+"' ]")
	kill := strings.Index(script, "tmux kill-session")
	if pane < 0 || kill < pane || !strings.Contains(script[pane:kill], "kill -TERM \"${crewship_p") {
		t.Fatalf("the pane group is not signalled before the session is killed:\n%s", script)
	}
}
