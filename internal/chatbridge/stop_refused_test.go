package chatbridge

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// stopRefusedContainer refuses signals from inside; its runtime may end the
// agent, never the command the agent had started.
type stopRefusedContainer struct {
	*scriptedContainer
	canEnd, ended bool
	onAgent       func()
}

func (c *stopRefusedContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if strings.Contains(strings.Join(cfg.Cmd, " "), "command -v tmux >/dev/null 2>&1 &&") {
		return &provider.ExecResult{ExecID: "no-tmux", Reader: io.NopCloser(strings.NewReader(""))}, nil
	}
	if !execHasHome(cfg.Env) && strings.Contains(strings.Join(cfg.Cmd, " "), "crewship_tree()") {
		out := "DENIED\nROOT\nPRESENT"
		if c.ended {
			out = "PRESENT"
		}
		return &provider.ExecResult{Reader: io.NopCloser(strings.NewReader(out))}, nil
	}
	if c.onAgent != nil && execHasHome(cfg.Env) {
		defer c.onAgent()
	}
	return c.scriptedContainer.Exec(ctx, cfg)
}

func (c *stopRefusedContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id == "agent-exec" {
		return !c.ended, 0, nil
	}
	if id == "no-tmux" {
		return false, 1, nil
	}
	return c.scriptedContainer.ExecInspect(ctx, id)
}

func (c *stopRefusedContainer) EndExec(context.Context, string, string) error {
	if !c.canEnd {
		return errors.ErrUnsupported
	}
	c.ended = true
	return nil
}

// The person who pressed Stop is told that it did not get through, or that a
// command may still finish; the stream ends exactly once either way.
func TestRefusedStopReachesWhoAsked(t *testing.T) {
	for _, canEnd := range []bool{false, true} {
		t.Run(map[bool]string{false: "agent works on", true: "command may finish"}[canEnd], func(t *testing.T) {
			resolver := &capResolver{info: baseInfo()}
			b := testBridgeWithContainer(t, resolver, &stopRefusedContainer{scriptedContainer: &scriptedContainer{agentOutput: claudeSuccessOutput(0)}, canEnd: canEnd})
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			ends := 0
			err := b.HandleChatMessage(ctx, "user-1", "stop-refused", "hi", func(e ws.ChatEvent) {
				if e.Type == "text" {
					cancel(ws.ErrExplicitStopRequested)
				}
				if meta, _ := e.Metadata.(map[string]any); e.Type == "done" && meta["reason"] == "detached_still_running" {
					ends++
				}
			})
			if errors.Is(err, ws.ErrStopUnsupported) == canEnd || ws.StreamAlreadyEnded(err) == canEnd || (ends == 1) == canEnd {
				t.Fatalf("canEnd=%v: err=%v, ends=%d", canEnd, err, ends)
			}
			if !canEnd {
				if len(resolver.runUpdates) != 0 {
					t.Fatalf("a run that works on was closed: %+v", resolver.runUpdates)
				}
				return
			}
			if !errors.Is(err, ws.ErrCommandMayFinish) {
				t.Fatalf("the leftover command is not reported: %v", err)
			}
			if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "CANCELLED" || resolver.runUpdates[0].metadata["command_may_finish"] != true {
				t.Fatalf("run updates %+v", resolver.runUpdates)
			}
		})
	}
}

// An agent stopped before it had written anything leaves a mark in the history:
// the live state is gone with the next message.
func TestStopBeforeAnyTextStaysInTheHistory(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	c := &stopRefusedContainer{scriptedContainer: &scriptedContainer{agentOutput: "{\"type\":\"system\",\"subtype\":\"init\"}\n"}, canEnd: true}
	c.onAgent = func() { cancel(ws.ErrExplicitStopRequested) }
	resolver := &capResolver{info: baseInfo()}
	b := testBridgeWithContainer(t, resolver, c)
	saved := 0
	err := b.HandleChatMessage(ctx, "user-1", "stop-silent", "hi", func(e ws.ChatEvent) {
		if e.Type == MessageSavedEventType {
			if meta, _ := e.Metadata.(map[string]any); meta[InterruptedMetadataKey] == true {
				saved++
			}
		}
	})
	if !errors.Is(err, ws.ErrRunCancelled) {
		t.Fatalf("not stopped: %v", err)
	}
	msgs, err := b.convStore.Read(t.Context(), "stop-silent", 0, 0)
	if err != nil || len(msgs) != 2 || saved != 1 {
		t.Fatalf("history %+v, told %d times, %v", msgs, saved, err)
	}
	m := msgs[1]
	if meta, _ := m.Metadata.(map[string]any); m.Role != conversation.RoleAssistant || m.Content != "" || m.RunID == "" || meta[InterruptedMetadataKey] != true {
		t.Fatalf("the stop is not marked: %+v", m)
	}
	if len(resolver.increments) != 1 || resolver.increments[0] != 1 {
		t.Fatalf("the mark counts as a message: %v", resolver.increments)
	}
}

// Stop on the agent's page ends the chat's turn as stopped. It is not an error
// of the message, and nobody in the chat had asked for it.
func TestAgentStopEndsTheChatTurnQuietly(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	b := testBridgeWithContainer(t, resolver, &stopRefusedContainer{scriptedContainer: &scriptedContainer{agentOutput: claudeSuccessOutput(0)}, canEnd: true})
	var once sync.Once
	stopped := make(chan error, 1)
	marked := false
	err := b.HandleChatMessage(t.Context(), "user-1", "stop-page", "hi", func(e ws.ChatEvent) {
		if e.Type == "error" {
			t.Errorf("the chat shows an error: %+v", e)
		}
		if meta, _ := e.Metadata.(map[string]any); meta[InterruptedMetadataKey] == true {
			marked = true
		}
		if e.Type == "text" {
			once.Do(func() {
				asked := b.orch.RunStopRequested(resolver.runCreates[0])
				go func() { _, err := b.orch.StopAgentOutcome(context.Background(), "agent-1"); stopped <- err }()
				<-asked
			})
		}
	})
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, ws.ErrRunStopped) || errors.Is(err, ws.ErrRunCancelled) || !marked {
		t.Fatalf("ended with %v, marked = %v", err, marked)
	}
	if u := resolver.runUpdates; len(u) != 1 || u[0].status != "CANCELLED" || u[0].metadata["stop_origin"] != "agent_stop" || u[0].metadata["command_may_finish"] != true {
		t.Fatalf("run updates %+v", u)
	}
}
