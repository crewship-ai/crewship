package chatbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// blockedInventoryContainer answers the agent and then hangs on the first
// package listing until release is closed.
type blockedInventoryContainer struct {
	*scriptedContainer
	once             sync.Once
	started, release chan struct{}
}

func (c *blockedInventoryContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if strings.Contains(strings.Join(cfg.Cmd, " "), "dpkg-query") {
		c.once.Do(func() { close(c.started) })
		<-c.release
	}
	return c.scriptedContainer.Exec(ctx, cfg)
}

type inventoryJournal struct {
	snapshots chan orchestrator.JournalEntry
}

func (j inventoryJournal) Emit(_ context.Context, e orchestrator.JournalEntry) (string, error) {
	if e.Type == "container.snapshot" {
		j.snapshots <- e
	}
	return "id", nil
}

func TestReplyIsSavedAndDoneSentWhileInventoryHangs(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &blockedInventoryContainer{
		scriptedContainer: &scriptedContainer{agentOutput: claudeSuccessOutput(1)},
		started:           make(chan struct{}), release: make(chan struct{}),
	}
	b := testBridgeWithContainer(t, resolver, ctr)
	j := inventoryJournal{snapshots: make(chan orchestrator.JournalEntry, 2)}
	b.orch.SetJournal(j)
	var release sync.Once
	unblock := func() { release.Do(func() { close(ctr.release) }) }
	defer unblock()

	var events []ws.ChatEvent
	done := make(chan error, 1)
	go func() {
		done <- b.HandleChatMessage(context.Background(), "user-1", "sess-inventory", "hello", func(e ws.ChatEvent) { events = append(events, e) })
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the turn waited for the package inventory")
	}
	if len(events) == 0 || events[len(events)-1].Type != "done" {
		t.Fatalf("last events = %+v, want done", events[max(0, len(events)-1):])
	}
	messages, err := b.convStore.ReadTranscript(context.Background(), "sess-inventory")
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[1].Role != "assistant" || messages[1].Content != "Hello world" {
		t.Fatalf("saved history = %+v", messages)
	}
	select {
	case <-ctr.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the inventory never started after the turn")
	}
	if len(j.snapshots) != 0 {
		t.Fatal("inventory recorded while its probe is blocked")
	}
	unblock()
	select {
	case e := <-j.snapshots:
		if e.AgentID != "agent-1" || e.Payload["run_id"] != messages[1].RunID {
			t.Fatalf("inventory names run %v of agent %q, want %q", e.Payload["run_id"], e.AgentID, messages[1].RunID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the inventory was lost")
	}
}

func TestReplyTimingsAreLoggedWithoutContent(t *testing.T) {
	var logs bytes.Buffer
	b := testBridgeWithContainer(t, &capResolver{info: baseInfo()}, &scriptedContainer{agentOutput: claudeSuccessOutput(1)})
	b.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	if err := b.HandleChatMessage(context.Background(), "user-1", "sess-timings", "hello", func(ws.ChatEvent) {}); err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(logs.String()) {
		if !strings.Contains(line, `"chat reply timings"`) {
			continue
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"run_id", "agent_id", "run_end_ms", "save_ms", "last_text_to_saved_ms"} {
			if _, ok := got[key]; !ok {
				t.Errorf("%s missing in %s", key, line)
			}
		}
		if strings.Contains(line, "Hello") {
			t.Errorf("reply text in the log: %s", line)
		}
		return
	}
	t.Fatal("no chat reply timings logged")
}
