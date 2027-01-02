package chatbridge

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
)

type pairResolver struct{ *chatRecordingResolver }

func (r pairResolver) ResolveHumanChat(ctx context.Context, user, chat string) (*ChatInfo, error) {
	v, err := r.chatRecordingResolver.ResolveHumanChat(ctx, user, chat)
	if err == nil && chat == "chat-b" {
		v.AgentID = "agent-2"
		v.AgentSlug = "other"
		v.HumanAuthority.AgentID = v.AgentID
	}
	return v, err
}

// Block only the first agent invocation. Setup commands and the other
// agent must remain runnable on the same bridge and SQLite queue.
type gatedPair struct {
	*recordingContainer
	conv             *conversation.Store
	entered, release chan struct{}
	mu               sync.Mutex
	starts           []string
}

func (c *gatedPair) trace() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.starts)
}

func (c *gatedPair) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if execHasHome(cfg.Env) && cfg.Stdin == nil {
		// Observe the gate at entry, before transcript I/O can delay the trace.
		startedEarly := false
		select {
		case <-c.release:
		default:
			startedEarly = true
		}
		var agent, chat string
		for _, e := range cfg.Env {
			if v, ok := strings.CutPrefix(e, "CREWSHIP_AGENT_ID="); ok {
				agent = v
			}
			if v, ok := strings.CutPrefix(e, "CREWSHIP_CHAT_ID="); ok {
				chat = v
			}
		}
		msgs, err := c.conv.Read(ctx, chat, 0, 20)
		if err != nil {
			return nil, err
		}
		var last string
		for _, m := range msgs {
			if m.Role == conversation.RoleUser {
				last = m.Content
			}
		}
		if startedEarly && chat == "chat-m2" {
			last = "started before release: " + last
		}
		c.mu.Lock()
		c.starts = append(c.starts, agent+"/"+chat+"/"+last)
		first := len(c.starts) == 1
		c.mu.Unlock()
		if first {
			close(c.entered)
			select {
			case <-c.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return c.recordingContainer.Exec(ctx, cfg)
}

func twoAgentFixture(t *testing.T, info *ChatInfo, ctr provider.ContainerProvider) (*Bridge, *chatqueue.Store, *conversation.Store) {
	t.Helper()
	d := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('user-1','u1@t.test'),('user-2','u2@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew-1','ws','Crew','test-crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-1','ws','crew-1','Agent','test-agent')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-2','ws','crew-1','Other','other')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('chat-b','ws','agent-2','user-1','CHAT','UI')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('chat-m1','ws','agent-1','user-1','CHAT','UI'),('chat-m2','ws','agent-1','user-1','CHAT','UI')`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	dir := t.TempDir()
	logger := slog.Default()
	conv := conversation.NewStore(dir, logger)
	resolver := &chatRecordingResolver{queueResolver: &queueResolver{countingResolver: countingResolver{mockResolver: mockResolver{info: info}}}}
	b := New(orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger), ctr, conv, logcollector.NewWriter(dir, logger), pairResolver{resolver}, BridgeConfig{}, logger)
	store := chatqueue.NewStore(d.DB)
	b.SetChatQueue(store, nil)
	return b, store, conv
}

func TestIndependentAgentWhileFirstExecBlockedFIFO(t *testing.T) {
	for i := range 5 {
		t.Run(fmt.Sprintf("round-%d", i+1), exerciseIndependentAgent)
	}
}

// A busy runner can stop for several seconds. Waiting longer hides nothing here:
// agent-1 is held until release, so an agent-2 that waits for it never completes.
const independentAgentWait = 30 * time.Second

func exerciseIndependentAgent(t *testing.T) {
	c := &gatedPair{recordingContainer: successContainer(), entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(c.release) })
	defer release()
	b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	c.conv = conv
	want := []string{"agent-1/chat-m1/A1", "agent-2/chat-b/B1", "agent-1/chat-m2/A2", "agent-1/chat-m2/A3"}
	checkTrace := func(n int) {
		t.Helper()
		if got := c.trace(); !slices.Equal(got, want[:n]) {
			t.Fatalf("Exec order %v, want %v", got, want[:n])
		}
	}
	checkTurns := func(chat string, expected ...string) {
		t.Helper()
		msgs, err := conv.Read(t.Context(), chat, 0, 20)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range msgs {
			switch m.Role {
			case conversation.RoleUser:
				got = append(got, "user:"+m.Content)
			case conversation.RoleAssistant:
				got = append(got, "assistant:"+m.Content)
			}
		}
		if !slices.Equal(got, expected) {
			t.Fatalf("%s turns %q, want %q", chat, got, expected)
		}
	}
	l := b.AgentRunLock()
	if !l.TryStart("agent-1") {
		t.Fatal("A busy")
	}
	queueSend(t, b, "user-1", "chat-m1", "A1")
	l.End("agent-1")
	select {
	case <-c.entered:
	case <-time.After(independentAgentWait):
		t.Fatal("A1 never entered Exec")
	}
	checkTrace(1)
	if !l.InFlight("agent-1") {
		t.Fatal("expected blocked A")
	}
	queueSend(t, b, "user-1", "chat-m2", "A2")
	queueSend(t, b, "user-1", "chat-m2", "A3")
	if !l.TryStart("agent-2") {
		t.Fatal("B busy")
	}
	queueSend(t, b, "user-1", "chat-b", "B1")
	l.End("agent-2")
	waitForWithin(t, independentAgentWait, "B completes before A is released", func() bool {
		return c.runs.Load() == 1 && chatUserTurns(conv, "chat-b", "B1") == 1 && !l.InFlight("agent-2") && !b.runInFlight("chat-b")
	})
	checkTrace(2)
	checkTurns("chat-b", "user:B1", "assistant:hi")
	checkTurns("chat-m1", "user:A1")
	checkTurns("chat-m2")
	items, err := q.List(t.Context(), "chat-m2")
	if err != nil || len(items) != 2 || items[0].Content != "A2" || items[1].Content != "A3" || !l.InFlight("agent-1") {
		t.Fatalf("A not held in FIFO: %v %v", items, err)
	}
	release()
	chats := []string{"chat-m1", "chat-m2", "chat-b"}
	waitForWithin(t, independentAgentWait, "drain", func() bool { return c.runs.Load() == 4 && settled(b, chats...) && !l.InFlight("agent-2") })
	for _, chat := range chats {
		if rows, e := q.List(t.Context(), chat); e != nil || len(rows) != 0 {
			t.Fatalf("remaining %s %v %v", chat, rows, e)
		}
	}
	checkTrace(4)
	checkTurns("chat-m1", "user:A1", "assistant:hi")
	checkTurns("chat-m2", "user:A2", "assistant:hi", "user:A3", "assistant:hi")
	checkTurns("chat-b", "user:B1", "assistant:hi")
}
