//go:build linux

package orchestrator

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// stubbornAgentContainer runs the agent as a real process that ignores TERM, and
// sends it the real stop. Everything else is the scripted container.
type stubbornAgentContainer struct {
	*covContainer
	output io.ReadCloser
	done   chan error
	code   atomic.Int64 // -1 while the process lives
}

func (c *stubbornAgentContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isStopProbe(covScript(cfg)) {
		return stopProcessContainer{}.Exec(ctx, cfg)
	}
	result, err := c.covContainer.Exec(ctx, cfg)
	if result != nil && result.ExecID == "agent-exec" {
		result.Reader = c.output
	}
	return result, err
}

func (c *stubbornAgentContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		code := c.code.Load()
		return code < 0, int(max(code, 0)), nil
	}
	return c.covContainer.ExecInspect(ctx, id)
}

func stubbornAgent(t *testing.T, output io.ReadCloser) (*stubbornAgentContainer, AgentRunRequest) {
	t.Helper()
	c := &stubbornAgentContainer{covContainer: covNewRunContainer(covRunOpts{}), output: output}
	c.code.Store(-1)
	req := covRunReq()
	req.RunID = NewRunID()
	cmd, done, out := startDirectRunProcess(t, req.RunID, []string{"sh", "-c", "trap '' TERM; while :; do sleep 0.1; done"})
	loc := RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID}
	if err := awaitDirectRunAlive(New(stopProcessContainer{}, newMemState(), covQuietLogger()), loc, done, out, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	go func() {
		<-done
		code := cmd.ProcessState.ExitCode()
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
		c.code.Store(int64(code))
	}()
	return c, req
}

// A run over its limit went on for the whole monitoring budget, half an hour by
// default, and was then sent one TERM. The limit itself has to end it, also when
// its output was lost before and its CLI does not listen to TERM.
func TestTimeLimitEndsAnAgentThatIgnoresTerm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output func(*testing.T) io.ReadCloser
	}{
		{"its output is still read", func(t *testing.T) io.ReadCloser {
			r, w := io.Pipe()
			t.Cleanup(func() { _ = w.Close() })
			return r
		}},
		{"its output was lost", func(*testing.T) io.ReadCloser { return io.NopCloser(strings.NewReader("")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, req := stubbornAgent(t, tc.output(t))
			state := newMemState()
			o := New(c, state, covQuietLogger())
			req.TimeoutSecs = 1
			var exits []int
			req.OnExecTerminal = func(code int) { exits = append(exits, code) }
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			started := time.Now()
			err := o.RunAgent(ctx, req, nil)
			var limit *RunOutputError
			if !errors.As(err, &limit) || limit.Reason != RunOutputDeadline || limit.DeadlineSource != RunDeadlineAgent ||
				limit.Limit != time.Second || limit.FinishedAt.IsZero() || errors.Is(err, ErrDetachedStillRunning) {
				t.Fatalf("after %s: %v", time.Since(started), err)
			}
			if len(exits) != 1 || exits[0] != 137 || c.code.Load() != 137 {
				t.Fatalf("observed exits %v, the process ended with %d", exits, c.code.Load())
			}
			if got := covRunStatus(t, state, req.RunID); got != "error" {
				t.Fatalf("run status %s", got)
			}
			if _, held := o.detachedHoldRunID(req.AgentID); held || len(o.runSem) != 0 {
				t.Fatal("the agent is still reserved")
			}
		})
	}
}

// The monitoring budget can run out before a longer limit. Its stop gets to KILL
// as well, and the turn learns that the process has ended.
func TestMonitoringBudgetStopsAnAgentThatIgnoresTerm(t *testing.T) {
	c, req := stubbornAgent(t, io.NopCloser(strings.NewReader("")))
	o := New(c, newMemState(), covQuietLogger())
	o.SetDetachedExecMonitoring(6*time.Second, 10*time.Millisecond)
	req.TimeoutSecs = 60
	var exits []int
	req.OnExecTerminal = func(code int) { exits = append(exits, code) }
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if err := o.RunAgent(ctx, req, nil); !errors.Is(err, ErrDetachedExecStopped) {
		t.Fatal(err)
	}
	if len(exits) != 1 || exits[0] != 137 {
		t.Fatalf("observed exits %v", exits)
	}
}
