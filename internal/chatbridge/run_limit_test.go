package chatbridge

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// overLimitContainer runs an agent that is still at work when its limit passes.
type overLimitContainer struct {
	outputFailureContainer
	silent atomic.Bool // the stop gets no answer
	ended  atomic.Bool
	left   bool // the agent ends, a command it had started does not
}

func (c *overLimitContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	// The command that starts the agent closes an older session too.
	if !execHasHome(cfg.Env) && strings.Contains(strings.Join(cfg.Cmd, " "), "tmux kill-session") {
		if c.silent.Load() {
			return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(""))}, nil
		}
		c.ended.Store(true)
		if c.left {
			return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader("DIRECT\nDENIED\nPRESENT\n"))}, nil
		}
	}
	return c.outputFailureContainer.Exec(ctx, cfg)
}

func (c *overLimitContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		return !c.ended.Load(), 143, nil
	}
	return c.scriptedContainer.ExecInspect(ctx, id)
}

// The chat says that the limit ended the reply and keeps what was written, also
// when nobody could confirm yet that the process is gone.
func TestChatOverItsTimeLimitKeepsTheReplyAndSaysWhy(t *testing.T) {
	const partial = `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial response"}}}
`
	const limitMessage = "The agent exceeded its time limit (1 s). Files saved so far are kept. Increase the limit in the agent settings."
	for name, message := range map[string]string{
		"its end is confirmed": limitMessage, "its end is not confirmed": limitMessage,
		"a command it started is left": limitMessage + " A command it had started may still finish, with its effects.",
	} {
		unconfirmed := name == "its end is not confirmed"
		t.Run(name, func(t *testing.T) {
			pipe, writer := io.Pipe()
			t.Cleanup(func() { _ = writer.Close() })
			c := &overLimitContainer{outputFailureContainer: outputFailureContainer{reader: struct {
				io.Reader
				io.Closer
			}{io.MultiReader(strings.NewReader(partial), pipe), pipe}}}
			c.silent.Store(unconfirmed)
			c.left = message != limitMessage
			t.Cleanup(func() { c.silent.Store(false); c.ended.Store(true) })
			info := baseInfo()
			info.TimeoutSecs = 1
			resolver := &outputFailureResolver{capResolver: capResolver{info: info}}
			b := testBridgeWithContainer(t, resolver, c)
			b.orch.SetDetachedExecMonitoring(time.Hour, 10*time.Millisecond)
			var ends []ws.ChatEvent
			err := b.HandleChatMessage(t.Context(), "user-1", "over-limit", "work long", func(e ws.ChatEvent) {
				if e.Type == "error" || e.Type == "done" {
					ends = append(ends, e)
				}
			})
			var limit *orchestrator.RunOutputError
			if unconfirmed {
				if err != nil || len(resolver.runUpdates) != 0 {
					t.Fatalf("an unconfirmed end was recorded: %v, %+v", err, resolver.runUpdates)
				}
			} else if !errors.As(err, &limit) || len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "TIMEOUT" {
				t.Fatalf("%v, %+v", err, resolver.runUpdates)
			}
			if len(ends) == 0 || ends[0].Type != "error" || ends[0].Content != message {
				t.Fatalf("the open chat was told %+v", ends)
			}
			saved, err := b.convStore.Read(t.Context(), "over-limit", 0, 0)
			if err != nil || len(saved) != 2 || saved[1].Content != "partial response" || saved[1].RunID == "" ||
				len(saved[1].Parts) == 0 || saved[1].Parts[len(saved[1].Parts)-1].Content != message {
				t.Fatalf("after a reload: %+v, %v", saved, err)
			}
		})
	}
}

type endTimeResolver struct {
	ChatResolver
	calls []string
}

func (r *endTimeResolver) UpdateRunWithCompletion(_ context.Context, _, _ string, _ *int, _ *string, _ map[string]interface{}, at string) error {
	r.calls = append(r.calls, at)
	return nil
}

func TestUpdateEndedRunPrefersTheCapturedEnd(t *testing.T) {
	r := &endTimeResolver{}
	for _, tc := range [][2]string{{"captured", "observed"}, {"", "observed"}} {
		if err := UpdateEndedRun(t.Context(), r, "run", "COMPLETED", nil, nil, nil, tc[0], tc[1]); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.calls) != 2 || r.calls[0] != "captured" || r.calls[1] != "observed" {
		t.Fatalf("recorded ends: %v", r.calls)
	}
	if err := UpdateEndedRun(t.Context(), struct{ ChatResolver }{}, "run", "COMPLETED", nil, nil, nil, "captured", ""); err == nil {
		t.Fatal("a captured end was dropped")
	}
}

func TestChatSaysWhyTheOutputEndedTheAgent(t *testing.T) {
	for reason, want := range map[string]string{orchestrator.RunOutputLimit: "(64 MB)", orchestrator.RunOutputCapture: "could not be recorded"} {
		status, message, fields := chatOutputFailure(&orchestrator.RunOutputError{Reason: reason})
		if status != "FAILED" || !strings.Contains(message, want) || fields["reason"] != reason {
			t.Errorf("%s: %s %q %v", reason, status, message, fields)
		}
	}
}
