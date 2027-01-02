package chatbridge

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// stoppedStartContainer is stopped by the person while it starts.
type stoppedStartContainer struct {
	*scriptedContainer
	stop  func()
	fails bool
	runs  int
}

func (c *stoppedStartContainer) EnsureCrewRuntime(ctx context.Context, cfg provider.CrewConfig) (string, error) {
	c.stop()
	if c.fails {
		return "", fmt.Errorf(`create container: Post "http://%%2Fvar%%2Frun%%2Fdocker.sock/v1.47/containers/create": %w`, ctx.Err())
	}
	return c.scriptedContainer.EnsureCrewRuntime(ctx, cfg)
}

func (c *stoppedStartContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if execHasHome(cfg.Env) {
		c.runs++
	}
	return c.scriptedContainer.Exec(ctx, cfg)
}

// A stop during "Starting container..." used to be told as a failure of the
// container runtime, and neither it nor the stop reached the chat.
func TestStopWhileTheContainerStartsIsAStop(t *testing.T) {
	for _, fails := range []bool{true, false} {
		t.Run(map[bool]string{true: "the start is cut off", false: "the start still succeeds"}[fails], func(t *testing.T) {
			ctx, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			c := &stoppedStartContainer{scriptedContainer: &scriptedContainer{agentOutput: claudeSuccessOutput(0)}, fails: fails}
			c.stop = func() {
				if err := stop.Request(); err != nil {
					t.Error(err)
				}
			}
			b := testBridgeWithContainer(t, &capResolver{info: baseInfo()}, c)
			saved := 0
			err := b.HandleChatMessage(ctx, "user-1", "early-stop", "hi", func(e ws.ChatEvent) {
				if e.Type == "error" {
					t.Errorf("the person is told of a failure: %s", e.Content)
				}
				if meta, _ := e.Metadata.(map[string]any); e.Type == MessageSavedEventType && meta[InterruptedMetadataKey] == true {
					saved++
				}
			})
			if !ws.EndedByStop(err) || saved != 1 || c.runs != 0 {
				t.Fatalf("answer %v, %d stops shown, %d agents started", err, saved, c.runs)
			}
			msgs, err := b.convStore.Read(t.Context(), "early-stop", 0, 0)
			if err != nil || len(msgs) != 2 || msgs[0].Content != "hi" || msgs[1].Content != "" ||
				!strings.Contains(fmt.Sprint(msgs[1].Metadata), InterruptedMetadataKey+":true") {
				t.Fatalf("after a reload the chat holds %+v, %v", msgs, err)
			}
		})
	}
}

// earlyStopResolver is stopped while the chat is still being looked up.
type earlyStopResolver struct {
	*capResolver
	stop   func()
	titled string
}

func (r *earlyStopResolver) ResolveHumanChat(ctx context.Context, userID, chatID string) (*ChatInfo, error) {
	r.stop()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return r.capResolver.ResolveHumanChat(ctx, userID, chatID)
}

func (r *earlyStopResolver) UpdateChatTitle(ctx context.Context, _, title string) error {
	r.titled = title
	return ctx.Err()
}

// A stop right after the send used to lose the person's message.
func TestStopBeforeTheMessageIsSavedKeepsIt(t *testing.T) {
	ctx, stop := ws.NewRunStop(t.Context())
	defer stop.End()
	resolver := &earlyStopResolver{capResolver: &capResolver{info: baseInfo()}, stop: func() {
		if err := stop.Request(); err != nil {
			t.Error(err)
		}
	}}
	c := &stoppedStartContainer{scriptedContainer: &scriptedContainer{}, stop: func() { t.Error("the container was started") }}
	b := testBridgeWithContainer(t, resolver, c)
	err := b.HandleChatMessage(ctx, "user-1", "stop-at-once", "hi", func(e ws.ChatEvent) {
		if e.Type == "error" {
			t.Errorf("the person is told of a failure: %s", e.Content)
		}
	})
	msgs, readErr := b.convStore.Read(t.Context(), "stop-at-once", 0, 0)
	if !ws.EndedByStop(err) || readErr != nil || len(msgs) != 2 || msgs[0].Content != "hi" || resolver.titled != "hi" ||
		!strings.Contains(fmt.Sprint(msgs[1].Metadata), InterruptedMetadataKey+":true") {
		t.Fatalf("answer %v, title %q, chat %+v, %v", err, resolver.titled, msgs, readErr)
	}
}

// The server goes down before the message is saved. Nobody asked for a stop, so
// the chat says that nothing ran and that the message has to be sent again.
func TestShutdownBeforeTheMessageIsSavedSaysSo(t *testing.T) {
	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	resolver := &earlyStopResolver{capResolver: &capResolver{info: baseInfo()}, stop: shutdown}
	c := &stoppedStartContainer{scriptedContainer: &scriptedContainer{}, stop: func() { t.Error("the container was started") }}
	b := testBridgeWithContainer(t, resolver, c)
	told := ""
	err := b.HandleChatMessage(ctx, "user-1", "going-down", "hi", func(e ws.ChatEvent) {
		if e.Type == "error" {
			told += e.Content
		}
	})
	msgs, readErr := b.convStore.Read(t.Context(), "going-down", 0, 0)
	if err == nil || ws.EndedByStop(err) || told != notRunRestartReason || readErr != nil || len(msgs) != 2 || msgs[0].Content != "hi" || msgs[1].Content != notRunRestartReason {
		t.Fatalf("answer %v, told %q, chat %+v, %v", err, told, msgs, readErr)
	}
}
