package orchestrator

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// deniedContainer refuses every signal from inside. Its runtime ends the exec,
// which then has the exit code its CLI answers a stop with, or fails.
type deniedContainer struct {
	*covContainer
	code   int
	endErr error

	mu      sync.Mutex
	gone    bool
	signals []string
	ended   []string
}

func (c *deniedContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	script := covScript(cfg)
	if !isStopProbe(script) && !strings.Contains(script, "crewship_tree()") {
		return c.covContainer.Exec(ctx, cfg)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	denied := ""
	for _, sig := range []string{"INT", "TERM", "KILL"} {
		if strings.Contains(script, "kill -"+sig+" \"${crewship_p") {
			c.signals = append(c.signals, sig)
			denied = "DENIED\n"
		}
	}
	if c.gone {
		return covResult("stop", "DIRECT\nABSENT"), nil
	}
	return covResult("stop", "TREE 7:70\nDIRECT\n"+denied+"ROOT\nPRESENT"), nil
}

func (c *deniedContainer) EndExec(_ context.Context, containerID, execID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = append(c.ended, containerID+"/"+execID)
	c.gone = c.gone || c.endErr == nil
	return c.endErr
}

func (c *deniedContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id != "agent-exec" {
		return c.covContainer.ExecInspect(ctx, id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.gone, c.code, nil
}

// Every CLI that ends on SIGTERM takes the same way where the container refuses
// signals: its own first signal, then once the runtime's end of exactly this
// exec. Codex is asked with SIGINT first and exits with 1 either way.
func TestEveryMeasuredCLIIsEndedThroughTheRuntime(t *testing.T) {
	for _, cli := range []struct {
		adapter, signal string
		codes           []int
	}{
		{"CLAUDE_CODE", "TERM", []int{143, 0}},
		{"OPENCODE", "TERM", []int{143, 0, 1}},
		{"CODEX_CLI", "INT", []int{1, 143}},
	} {
		for _, code := range cli.codes {
			for _, page := range []string{"chat", "agent"} {
				for _, endErr := range []error{nil, errors.New("HTTP 500")} {
					name := cli.adapter + "/" + page + "/" + map[bool]string{true: "ended", false: "runtime fails"}[endErr == nil]
					t.Run(name, func(t *testing.T) {
						c := &deniedContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"}), code: code, endErr: endErr}
						state := newMemState()
						o := New(c, state, covQuietLogger())
						o.detachedPollInterval = 10 * time.Millisecond
						req := covRunReq()
						req.RunID, req.CLIAdapter = "measured-cli", cli.adapter
						ctx, stop := context.WithCancelCause(t.Context())
						defer stop(nil)
						started, ended := make(chan struct{}), make(chan error, 1)
						req.OnExecStarted = func(string) { close(started) }
						go func() { ended <- o.RunAgent(ctx, req, nil) }()
						<-started
						if page == "chat" {
							stop(ws.ErrExplicitStopRequested)
						} else {
							askCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
							defer cancel()
							out, err := o.StopAgentOutcome(askCtx, req.AgentID)
							if (out == AgentStopStopped) != (endErr == nil) || (err == nil) != (endErr == nil) {
								t.Fatalf("answered %q, %v", out, err)
							}
						}
						err := <-ended

						c.mu.Lock()
						signals, calls := c.signals, c.ended
						c.mu.Unlock()
						if len(signals) == 0 || signals[0] != cli.signal {
							t.Errorf("signals %v, want %s first", signals, cli.signal)
						}
						if len(calls) != 1 || calls[0] != req.ContainerID+"/agent-exec" {
							t.Errorf("the runtime ended %v", calls)
						}
						want := map[string]error{"chat": ErrExecutionStopConfirmed, "agent": ErrAgentStopped}[page]
						if endErr != nil {
							want = ErrDetachedStillRunning
						}
						if !errors.Is(err, want) || errors.Is(err, ErrExecutionStopConfirmed) != (page == "chat" && endErr == nil) {
							t.Errorf("ended with %v, want %v", err, want)
						}
						wantStatus := "cancelled"
						if endErr != nil {
							wantStatus = "running"
						}
						if got := covRunStatus(t, state, req.RunID); got != wantStatus {
							t.Errorf("recorded %s, want %s", got, wantStatus)
						}
						if endErr == nil {
							return
						}
						// Nothing had reached it. When it ends later its code is no
						// proof of a stop, not even Codex's 1 after a refused SIGINT.
						c.mu.Lock()
						c.gone, c.code = true, min(code, 1)
						c.mu.Unlock()
						for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
							if _, held := o.detachedHoldRunID(req.AgentID); !held {
								break
							} else if time.Now().After(deadline) {
								t.Fatal("still held")
							}
						}
						if got := covRunStatus(t, state, req.RunID); got == "cancelled" || got == "running" {
							t.Errorf("its own end is recorded as %s", got)
						}
					})
				}
			}
		}
	}
}
