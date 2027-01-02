package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

func stopAsked(o *Orchestrator, runID string) bool {
	select {
	case <-o.RunStopRequested(runID):
		return true
	default:
		return false
	}
}

// heldAgentContainer runs an agent that survives every stop until gate closes.
type heldAgentContainer struct {
	*covContainer
	gate chan struct{}
}

func (c *heldAgentContainer) held() bool {
	select {
	case <-c.gate:
		return false
	default:
		return true
	}
}

func (c *heldAgentContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if script := covScript(cfg); strings.Contains(script, "kill -TERM") || strings.Contains(script, "kill -KILL") {
		if c.held() {
			return covResult("tmux-stop", "PRESENT"), nil
		}
		return covResult("tmux-stop", "ABSENT"), nil
	}
	return c.covContainer.Exec(ctx, cfg)
}

func (c *heldAgentContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		return c.held(), 143, nil
	}
	return c.covContainer.ExecInspect(ctx, id)
}

// The agent's process may be waiting for the very work that has to stop, so the
// request must be known while the process still runs.
func TestStopIsKnownWhileTheProcessStillRuns(t *testing.T) {
	c := &heldAgentContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"}), gate: make(chan struct{})}
	o := New(c, newMemState(), covQuietLogger())
	req := covRunReq()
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
	if stopAsked(o, "another-run") {
		t.Fatal("another run is asked to stop")
	}
	close(c.gate)
	if err := <-ended; !errors.Is(err, ErrExecutionStopConfirmed) {
		t.Fatalf("the stop is not confirmed: %v", err)
	}
	if !stopAsked(o, req.RunID) {
		t.Fatal("work that asks after the end does not learn about the stop")
	}
}

func TestOnlyAPersonsStopIsAStopRequest(t *testing.T) {
	for name, end := range map[string]func(context.CancelCauseFunc){
		"the server ends":    func(c context.CancelCauseFunc) { c(errors.New("shutdown")) },
		"the agent finishes": func(context.CancelCauseFunc) {},
	} {
		t.Run(name, func(t *testing.T) {
			o := New(covNewRunContainer(covRunOpts{stream: "{}\n", tmuxStopOut: "ABSENT"}), newMemState(), covQuietLogger())
			req := covRunReq()
			ctx, cancel := context.WithCancelCause(t.Context())
			req.OnExecStarted = func(string) { end(cancel) }
			_ = o.RunAgent(ctx, req, nil)
			cancel(ws.ErrExplicitStopRequested) // too late to be about this run
			time.Sleep(20 * time.Millisecond)
			if stopAsked(o, req.RunID) {
				t.Fatal("recorded as a person's stop")
			}
		})
	}
}

// Stopping the agent asks for each of its runs, and for no other.
func TestStoppingAnAgentAsksForItsOwnRuns(t *testing.T) {
	o := New(&mockContainer{}, newMemState(), covQuietLogger())
	for run, agent := range map[string]string{"run-a": "a", "run-b": "b"} {
		ctx, finish, err := o.trackAgentRun(t.Context(), &AgentRunRequest{RunID: run, AgentID: agent})
		if err != nil {
			t.Fatal(err)
		}
		if agent == "a" {
			context.AfterFunc(ctx, finish)
		} else {
			defer finish()
		}
	}
	if _, err := o.StopAgentOutcome(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if !stopAsked(o, "run-a") || stopAsked(o, "run-b") {
		t.Fatal("the stop did not ask for exactly the agent's own run")
	}
}
