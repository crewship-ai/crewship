package chatbridge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// queueResolver records which person each run resolved the chat as. Like the
// host it hands each person their authority receipt, and a fenced resolve (a
// receipt on ctx) of a revoked person is refused with 404.
type queueResolver struct {
	countingResolver
	mu      sync.Mutex
	users   []string
	chats   []string
	revoked map[string]bool
	titles  []string
}

func (r *queueResolver) UpdateChatTitle(_ context.Context, _, title string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.titles = append(r.titles, title)
	return nil
}

func (r *queueResolver) ResolveHumanChat(ctx context.Context, user, chat string) (*ChatInfo, error) {
	r.mu.Lock()
	r.users = append(r.users, user)
	r.chats = append(r.chats, chat)
	info := *r.info
	revoked := r.revoked[user]
	r.mu.Unlock()
	if r.err != nil {
		return &info, r.err
	}
	if fenced := chataudience.ReceiptFromContext(ctx); fenced != nil && (revoked || fenced.UserID != user) {
		return nil, &ResolveStatusError{Status: 404}
	}
	if revoked {
		return nil, &ResolveStatusError{Status: 404}
	}
	info.HumanAuthority = &chataudience.Receipt{UserID: user, ChatID: chat, WorkspaceID: info.WorkspaceID, AgentID: info.AgentID, MemberID: "m-" + user, MemberRevision: 1, ChatRevision: 1, ChatGeneration: "g"}
	return &info, nil
}

// revoke makes every later resolve of user fail, as a revoked session does.
func (r *queueResolver) revoke(user string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.revoked == nil {
		r.revoked = map[string]bool{}
	}
	r.revoked[user] = true
}

func (r *queueResolver) setInfo(f func(*ChatInfo)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r.info)
}

// countingFailContainer fails every environment start and counts them, so
// a test sees how many runs really started.
type countingFailContainer struct {
	failContainer
	starts atomic.Int32
}

func (c *countingFailContainer) EnsureCrewRuntime(ctx context.Context, cfg provider.CrewConfig) (string, error) {
	c.starts.Add(1)
	return c.failContainer.EnsureCrewRuntime(ctx, cfg)
}

const queueChat = "chat-q"

var claudeLoginCredential = orchestrator.Credential{ID: "claude-login", EnvVarName: "CLAUDE_CODE_OAUTH_TOKEN", PlainValue: "sk-ant-oat01-x", Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC"}

// queueChatInfo is a private-chat agent that can pay for its model.
func queueChatInfo() *ChatInfo {
	info := exclusivityChatInfo()
	info.LLMProvider = "ANTHROPIC"
	info.Credentials = []orchestrator.Credential{claudeLoginCredential}
	return info
}

func queueBridge(t *testing.T, info *ChatInfo) (*Bridge, *chatqueue.Store, *queueResolver, *countingFailContainer, *conversation.Store) {
	t.Helper()
	b, store, resolver, ctr, conv, _ := queueBridgeDB(t, info)
	return b, store, resolver, ctr, conv
}

// queueBridgeDB is queueBridge that also returns its database.
func queueBridgeDB(t *testing.T, info *ChatInfo) (*Bridge, *chatqueue.Store, *queueResolver, *countingFailContainer, *conversation.Store, *sql.DB) {
	t.Helper()
	d := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('user-1','u1@t.test'),('user-2','u2@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew-1','ws','Crew','test-crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-1','ws','crew-1','Agent','test-agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('` + queueChat + `','ws','agent-1','user-1','CHAT','UI')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('chat-m1','ws','agent-1','user-1','CHAT','UI'),('chat-m2','ws','agent-1','user-1','CHAT','UI'),('chat-m3','ws','agent-1','user-1','CHAT','UI'),('chat-m4','ws','agent-1','user-1','CHAT','UI'),('chat-m5','ws','agent-1','user-1','CHAT','UI')`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	dir := t.TempDir()
	logger := slog.Default()
	conv := conversation.NewStore(dir, logger)
	resolver := &queueResolver{countingResolver: countingResolver{mockResolver: mockResolver{info: info}}}
	ctr := &countingFailContainer{}
	b := New(orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger), ctr, conv, logcollector.NewWriter(dir, logger), resolver, BridgeConfig{}, logger)
	store := chatqueue.NewStore(d.DB)
	b.SetChatQueue(store, nil)
	return b, store, resolver, ctr, conv, d.DB
}

// loadSchema opens every connection of the pool and has it read the schema, so
// that no statement of the test pays for it later.
func loadSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	for range db.Stats().MaxOpenConnections {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.ExecContext(context.Background(), `SELECT 1 FROM chat_queued_messages`); err != nil {
			t.Fatal(err)
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForWithin(t, 5*time.Second, what, cond)
}

// waitForWithin is waitFor with its own deadline, for tests that run many
// agent turns one after the other: under -race on a slow runner each turn
// takes a few hundred milliseconds.
func waitForWithin(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func userTurns(t *testing.T, conv *conversation.Store, content string) int {
	t.Helper()
	msgs, _ := conv.Read(context.Background(), queueChat, 0, 200)
	n := 0
	for _, m := range msgs {
		if m.Role == conversation.RoleUser && (content == "" || m.Content == content) {
			n++
		}
	}
	return n
}

// A send with queue_if_busy during a live run is queued (not refused and not
// saved), keeps its author, and can be removed by that author only.
func TestQueue_EnqueueDuringRunAndRemove(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	if !b.tryMarkRunStart(queueChat) {
		t.Fatal("could not hold the chat")
	}
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "next question", func(ws.ChatEvent) {}, ws.ChatMessageOption{QueueIfBusy: true, MaxTurns: 4})
	var queued *ws.MessageQueued
	if !errors.As(err, &queued) || queued.ItemID == "" || queued.Position != 1 {
		t.Fatalf("send during a run: %v, want a queued answer", err)
	}
	q2, err := b.EnqueueIfBusy(ctx, "user-2", queueChat, "from user 2", ws.ChatMessageOption{QueueIfBusy: true})
	if err != nil || q2 == nil || q2.Position != 2 {
		t.Fatalf("ws enqueue: %+v %v", q2, err)
	}
	if userTurns(t, conv, "") != 0 || ctr.starts.Load() != 0 {
		t.Fatal("a queued message was saved or run")
	}
	items, _ := store.List(ctx, queueChat)
	if len(items) != 2 || items[0].UserID != "user-1" || items[1].UserID != "user-2" || items[0].MaxTurns != 4 {
		t.Fatalf("queue: %+v", items)
	}
	// Messages with client metadata are not queueable: today's refusal stays.
	if q, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, "x", ws.ChatMessageOption{Metadata: map[string]any{"page": "p"}}); q != nil || err != nil {
		t.Fatalf("metadata send queued: %+v %v", q, err)
	}
	// Without the flag a busy send keeps today's refusal.
	err = b.HandleChatMessage(ctx, "user-1", queueChat, "legacy", func(ws.ChatEvent) {})
	if !errors.Is(err, ws.ErrAgentBusy) || errors.As(err, &queued) {
		t.Fatalf("send without queue_if_busy: %v", err)
	}
	if err := b.RemoveQueued(ctx, queueChat, q2.ItemID, "user-1"); err == nil {
		t.Fatal("removed another person's queued message")
	}
	if err := b.RemoveQueued(ctx, queueChat, q2.ItemID, "user-2"); err != nil {
		t.Fatal(err)
	}
	state, _ := b.ChatQueue(ctx, queueChat)
	if len(state.Items) != 1 || state.Items[0].ID != queued.ItemID || state.Paused {
		t.Fatalf("after remove: %+v", state)
	}
	b.markRunEnd(queueChat)
}

// When the run ends successfully the next queued message starts on its own,
// as its author; a failed queued run pauses the rest.
func TestQueue_AutoStartOnCompletionKeepsAuthor(t *testing.T) {
	b, store, resolver, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.tryMarkRunStart(queueChat)
	if _, err := b.EnqueueIfBusy(ctx, "user-2", queueChat, "queued by user 2", ws.ChatMessageOption{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, "queued by user 1", ws.ChatMessageOption{}); err != nil {
		t.Fatal(err)
	}
	resolver.mu.Lock()
	resolver.users = nil
	resolver.mu.Unlock()
	b.markRunEnd(queueChat)
	b.afterQueuedTurn(queueChat, "agent-1", nil)

	waitFor(t, "the first queued message to run", func() bool { return userTurns(t, conv, "queued by user 2") == 1 })
	waitFor(t, "the queue to settle", func() bool {
		items, _ := store.List(ctx, queueChat)
		return len(items) == 1 && items[0].State == chatqueue.StatePaused && !b.runInFlight(queueChat)
	})
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs started, want 1 (the failed one pauses the rest)", got)
	}
	resolver.mu.Lock()
	users := append([]string(nil), resolver.users...)
	resolver.mu.Unlock()
	if len(users) == 0 || users[0] != "user-2" {
		t.Fatalf("queued run resolved as %v, want its author user-2", users)
	}
	if userTurns(t, conv, "queued by user 1") != 0 {
		t.Fatal("the paused message ran")
	}
	// Send now runs the paused message at once.
	items, _ := store.List(ctx, queueChat)
	started, err := b.SendQueuedNow(ctx, queueChat, items[0].ID, "user-1")
	if err != nil || !started {
		t.Fatalf("send now: %v %v", started, err)
	}
	waitFor(t, "send now to run", func() bool { return userTurns(t, conv, "queued by user 1") == 1 })
}

// "Send now" right after a failed run keeps its message going even when the
// message has to wait for the agent: the failed run paused the queue before it
// freed the chat and must not pause it again (merge queue,
// TestQueue_AutoStartOnCompletionKeepsAuthor).
func TestQueue_SendNowOutlivesTheEndOfAFailedRun(t *testing.T) {
	b, store, _, _, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	released, goOn := make(chan struct{}), make(chan struct{})
	var once, goOnOnce sync.Once
	proceed := func() { goOnOnce.Do(func() { close(goOn) }) }
	t.Cleanup(proceed)
	b.turnReleasedHook = func(string) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(released)
			<-goOn
		}
	}
	b.tryMarkRunStart(queueChat)
	for _, text := range []string{"fails", "sent now"} {
		if _, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, text, ws.ChatMessageOption{}); err != nil {
			t.Fatal(err)
		}
	}
	b.markRunEnd(queueChat)
	b.afterQueuedTurn(queueChat, "agent-1", nil)
	<-released // the first message failed and freed the chat; its run has not returned yet

	items, _ := store.List(ctx, queueChat)
	if len(items) != 1 || items[0].State != chatqueue.StatePaused {
		t.Fatalf("after the failed run: %+v, want the next message paused", items)
	}
	// The agent's mailbox, busy with the failed run, has the agent reserved, so
	// the message sent now is queued again to wait for it.
	if started, err := b.SendQueuedNow(ctx, queueChat, items[0].ID, "user-1"); err != nil || !started {
		t.Fatalf("send now: %v %v", started, err)
	}
	queued := func() bool {
		it, err := store.Get(ctx, queueChat, items[0].ID)
		return err == nil && it.State == chatqueue.StateQueued
	}
	waitFor(t, "the message to wait for the agent", queued)
	proceed()
	waitFor(t, "send now to run", func() bool { return userTurns(t, conv, "sent now") == 1 })
}

// "Send now" given after a run failed, while that run still holds the chat,
// is never undone by the run's last pause. Messages nobody sent stay paused.
func TestQueue_SendNowAfterAFailureStaysSent(t *testing.T) {
	for name, pausing := range map[string]bool{"before the last pause": false, "during the last pause": true} {
		t.Run(name, func(t *testing.T) {
			b, store, _, _, conv := queueBridge(t, queueChatInfo())
			ctx := context.Background()
			enqueue := func(text string) string {
				t.Helper()
				q, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, text, ws.ChatMessageOption{})
				if err != nil || q == nil {
					t.Fatalf("enqueue %s: %+v %v", text, q, err)
				}
				return q.ItemID
			}
			state := func(id string) string {
				it, err := store.Get(ctx, queueChat, id)
				if err != nil {
					return err.Error()
				}
				return it.State
			}
			b.tryMarkRunStart(queueChat)
			waiting, sent := enqueue("waiting"), enqueue("sent now")
			b.settleQueueBeforeRelease(queueChat, "agent-1", ws.ErrRunCancelled)
			if state(waiting) != chatqueue.StatePaused || state(sent) != chatqueue.StatePaused {
				t.Fatal("the failed run did not pause the queue")
			}
			if !b.agentRunLock.TryStart("agent-1") { // other work, so that the states can be read
				t.Fatal("the agent is not free")
			}
			if pausing {
				b.activeRunsMu.Lock()
				b.queueClaims[queueChat] = true // releaseTurn is pausing
				b.activeRunsMu.Unlock()
			}
			if _, err := b.SendQueuedNow(ctx, queueChat, sent, "user-1"); err != nil {
				t.Fatal(err)
			}
			added := enqueue("added after the failure")
			b.releaseTurn(queueChat, &chatTurn{claimed: true, agentID: "agent-1"}, ws.ErrRunCancelled)
			if got := state(sent); got == chatqueue.StatePaused {
				t.Fatal("the end of the failed run paused the message sent now")
			}
			if state(waiting) != chatqueue.StatePaused || state(added) != chatqueue.StatePaused {
				t.Fatalf("waiting is %s and added is %s, want both paused", state(waiting), state(added))
			}
			b.agentRunLock.End("agent-1")
			waitFor(t, "send now to run", func() bool { return userTurns(t, conv, "sent now") == 1 && !b.runInFlight(queueChat) })
			if n := userTurns(t, conv, ""); n != 1 {
				t.Fatalf("%d messages ran, want only the one sent now", n)
			}
		})
	}
}

// A queued message that fails before it is saved goes back to the queue only
// after its turn freed the chat. A message sent now or queued in between
// cannot start then, because one of the chat still counts as starting. It
// starts once that one is back, and what the failure paused stays paused.
func TestQueue_MessageSentWhileAFailedOneReturnsStarts(t *testing.T) {
	for _, tc := range []struct {
		name             string
		sendNow, mailbox bool
	}{
		{"send now, the failed one started by send now", true, false},
		{"send now, the failed one started by the mailbox", true, true},
		{"queued, the failed one started by send now", false, false},
		{"queued, the failed one started by the mailbox", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b, store, _, _, conv, db := queueBridgeDB(t, queueChatInfo())
			ctx := context.Background()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Error(err)
				}
			}
			enqueue := func(text string) string {
				t.Helper()
				authority := b.currentAuthority(ctx, "user-1", queueChat, nil)
				q, err := b.enqueueMessage(ctx, "user-1", queueChat, "agent-1", text, ws.ChatMessageOption{HumanAuthority: authority}, false)
				if err != nil {
					t.Errorf("enqueue %s: %v", text, err)
					return ""
				}
				return q.ItemID
			}
			// The turn fails when it ends its mailbox wait, before the save. A row
			// switches the failure: changing the schema during the run would make
			// every connection parse all of it again, which takes seconds under
			// -race and times out the read that starts the next message.
			exec(`CREATE TABLE fail_clear_on (x)`)
			exec(`CREATE TRIGGER fail_clear BEFORE UPDATE OF agent_id ON chat_queued_messages
				WHEN NEW.agent_id = '' AND EXISTS (SELECT 1 FROM fail_clear_on) BEGIN SELECT RAISE(FAIL, 'disk'); END`)
			loadSchema(t, db)

			b.tryMarkRunStart(queueChat)
			failing, waiting, next := enqueue("fails"), enqueue("waiting"), ""
			if tc.sendNow {
				next = enqueue("next")
			}
			b.markRunEnd(queueChat)

			exec(`INSERT INTO fail_clear_on VALUES (1)`)
			var once sync.Once
			b.turnReleasedHook = func(string) {
				once.Do(func() {
					exec(`DELETE FROM fail_clear_on`)
					if it, err := store.Get(ctx, queueChat, failing); err != nil || it.State != chatqueue.StateStarting {
						t.Errorf("the failed message is %+v (%v), want starting", it, err)
					}
					if !tc.sendNow {
						next = enqueue("next")
					} else if _, err := b.SendQueuedNow(ctx, queueChat, next, "user-1"); err != nil {
						t.Error(err)
					}
					// Every start tried meanwhile finds the failed one starting.
					time.Sleep(200 * time.Millisecond)
				})
			}
			if tc.mailbox {
				b.afterQueuedTurn(queueChat, "agent-1", nil)
			} else {
				exec(`UPDATE chat_queued_messages SET agent_id = 'agent-1' WHERE id = ?`, failing)
				if started, err := b.SendQueuedNow(ctx, queueChat, failing, "user-1"); err != nil || !started {
					t.Fatalf("start = %v, %v", started, err)
				}
			}
			waitFor(t, "the next message to run", func() bool { return userTurns(t, conv, "next") == 1 && !b.runInFlight(queueChat) })
			for _, id := range []string{failing, waiting} {
				if it, err := store.Get(ctx, queueChat, id); err != nil || it.State != chatqueue.StatePaused {
					t.Errorf("%q is %s (%v), want paused", it.Content, it.State, err)
				}
			}
			if n := userTurns(t, conv, ""); n != 1 {
				t.Errorf("%d messages ran, want only the next one", n)
			}
		})
	}
}

// The sweep starts a queued message that every other start missed, but not
// one of a chat whose run is live, a paused one, or one that just changed.
func TestQueue_SweepStartsAStrandedMessage(t *testing.T) {
	b, store, _, _, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	authority := encodeAuthority(b.currentAuthority(ctx, "user-1", queueChat, nil))
	paused, err := store.EnqueueWithAuthority(ctx, queueChat, "user-1", "paused", nil, 0, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PauseChat(ctx, queueChat); err != nil {
		t.Fatal(err)
	}
	stranded, err := store.EnqueueWithAuthority(ctx, queueChat, "user-1", "stranded", nil, 0, authority)
	if err != nil {
		t.Fatal(err)
	}
	still := func(when string) {
		t.Helper()
		if it, err := store.Get(ctx, queueChat, stranded.ID); err != nil || it.State != chatqueue.StateQueued {
			t.Fatalf("%s: %+v, %v, want it still queued", when, it, err)
		}
	}
	b.drainStrandedChats(ctx, strandedAfter)
	still("just queued")
	b.tryMarkRunStart(queueChat)
	b.drainStrandedChats(ctx, 0)
	still("the chat's run is live")
	b.markRunEnd(queueChat)

	b.drainStrandedChats(ctx, 0)
	waitFor(t, "the stranded message to run", func() bool { return userTurns(t, conv, "stranded") == 1 && !b.runInFlight(queueChat) })
	if it, err := store.Get(ctx, queueChat, paused.ID); err != nil || it.State != chatqueue.StatePaused || userTurns(t, conv, "") != 1 {
		t.Fatalf("the paused message is %+v (%v), want it still paused", it, err)
	}
}

// The same with "Send now" at any moment of the failed run's end.
func TestQueue_SendNowRacesTheEndOfAFailedRun(t *testing.T) {
	b, _, _, _, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	for i := range 15 {
		if !b.tryMarkRunStart(queueChat) {
			t.Fatal("the chat is busy")
		}
		text := fmt.Sprintf("sent now %d", i)
		q, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, text, ws.ChatMessageOption{})
		if err != nil || q == nil {
			t.Fatalf("enqueue: %+v %v", q, err)
		}
		b.settleQueueBeforeRelease(queueChat, "agent-1", ws.ErrRunCancelled)
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.releaseTurn(queueChat, &chatTurn{claimed: true, agentID: "agent-1"}, ws.ErrRunCancelled)
		}()
		if _, err := b.SendQueuedNow(ctx, queueChat, q.ItemID, "user-1"); err != nil {
			t.Fatal(err)
		}
		<-done
		waitFor(t, text+" to run", func() bool { return userTurns(t, conv, text) == 1 && !b.runInFlight(queueChat) })
	}
}

// A message queued while a failed turn pauses the queue is paused as well.
func TestQueue_MessageQueuedDuringThePauseIsPausedToo(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	b.tryMarkRunStart(queueChat)
	b.queueClaims[queueChat] = true // releaseTurn is pausing
	owed := b.runInFlightOrDrainOwed(queueChat)
	if freed, _ := b.endPausedTurn(queueChat); !owed || freed || !b.runInFlight(queueChat) {
		t.Fatal("the slot was freed although a message was queued during the pause")
	}
	if freed, sent := b.endPausedTurn(queueChat); !freed || sent || b.runInFlight(queueChat) || len(b.queueClaims)+len(b.owedDrains) != 0 {
		t.Fatal("the slot was not freed after the second pause")
	}
}

// A Stop (cancelled run) pauses the queue: nothing starts until Send now.
func TestQueue_StopPausesQueue(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.tryMarkRunStart(queueChat)
	q, _ := b.EnqueueIfBusy(ctx, "user-1", queueChat, "after stop", ws.ChatMessageOption{})
	b.releaseTurn(queueChat, &chatTurn{claimed: true, agentID: "agent-1"}, ws.ErrRunCancelled)
	b.afterQueuedTurn(queueChat, "agent-1", ws.ErrRunCancelled)
	time.Sleep(100 * time.Millisecond)
	it, err := store.Get(ctx, queueChat, q.ItemID)
	if err != nil || it.State != chatqueue.StatePaused || ctr.starts.Load() != 0 {
		t.Fatalf("after stop: %+v %v starts=%d", it, err, ctr.starts.Load())
	}
	if st, _ := b.ChatQueue(ctx, queueChat); !st.Paused {
		t.Fatal("queue state does not say paused")
	}
	// Another successful turn does not resume a paused queue.
	b.afterQueuedTurn(queueChat, "agent-1", nil)
	time.Sleep(100 * time.Millisecond)
	if ctr.starts.Load() != 0 {
		t.Fatal("a paused message started on its own")
	}
	if started, err := b.SendQueuedNow(ctx, queueChat, q.ItemID, "user-2"); err == nil || started {
		t.Fatalf("another user resumed the message: started=%v err=%v", started, err)
	}
	if started, err := b.SendQueuedNow(ctx, queueChat, q.ItemID, "user-1"); err != nil || !started {
		t.Fatalf("author resume: started=%v err=%v", started, err)
	}
	waitFor(t, "the resumed message to finish", func() bool {
		return userTurns(t, conv, "after stop") == 1 && !b.runInFlight(queueChat)
	})
	if st, err := b.ChatQueue(ctx, queueChat); err != nil || st.Paused || len(st.Items) != 0 || ctr.starts.Load() != 1 {
		t.Fatalf("after resume: %+v err=%v starts=%d", st, err, ctr.starts.Load())
	}
}

// After a restart queued messages stay, paused, and nothing runs.
func TestQueue_SurvivesRestartPaused(t *testing.T) {
	b, store, _, ctr, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.tryMarkRunStart(queueChat)
	q, _ := b.EnqueueIfBusy(ctx, "user-1", queueChat, "before restart", ws.ChatMessageOption{})
	// A new process: new bridge, same database.
	b2 := New(b.orch, ctr, b.convStore, b.logWriter, b.resolver, BridgeConfig{}, slog.Default())
	b2.SetChatQueue(store, nil)
	if err := b2.RecoverQueueAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	b2.afterQueuedTurn(queueChat, "agent-1", nil)
	time.Sleep(100 * time.Millisecond)
	it, err := store.Get(ctx, queueChat, q.ItemID)
	if err != nil || it.State != chatqueue.StatePaused || ctr.starts.Load() != 0 {
		t.Fatalf("after restart: %+v %v starts=%d", it, err, ctr.starts.Load())
	}
}

// B9: a message refused for a missing model credential is kept and marked
// waiting; once a credential appears it runs exactly once, however many
// sweeps race for it.
func TestCredentialWait_RunsOnceAfterCredentialAdded(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	b, store, resolver, ctr, conv := queueBridge(t, info)
	ctx := context.Background()
	var events []ws.ChatEvent
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "summarise the sheet", func(e ws.ChatEvent) { events = append(events, e) }, ws.ChatMessageOption{DeferOnMissingCredential: true})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != notRunCredentialCode {
		t.Fatalf("send without a credential: %v", err)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started without a credential")
	}
	flagged := false
	for _, e := range events {
		if m, ok := e.Metadata.(map[string]any); ok && e.Type == "error" && m["waiting_for_credential"] == true && m["message_id"] == kept.MessageID {
			flagged = true
		}
	}
	if !flagged {
		t.Fatalf("no waiting_for_credential flag on the error: %+v", events)
	}
	if waits, _ := store.ChatWaits(ctx, queueChat); len(waits) != 1 || waits[0].MessageID != kept.MessageID || waits[0].UserID != "user-1" {
		t.Fatalf("waits: %+v", waits)
	}
	// No credential yet: the sweep leaves it waiting.
	if n := b.SweepCredentialWaits(ctx); n != 0 {
		t.Fatalf("swept %d without a credential", n)
	}
	resolver.setInfo(func(i *ChatInfo) {
		i.Credentials = []orchestrator.Credential{claudeLoginCredential}
	})
	var started atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); started.Add(int32(b.SweepCredentialWaits(ctx))) }()
	}
	wg.Wait()
	if started.Load() != 1 {
		t.Fatalf("%d sweeps started the waiting message, want 1", started.Load())
	}
	waitFor(t, "the waiting message to run and settle", func() bool {
		waits, _ := store.ChatWaits(ctx, queueChat)
		return len(waits) == 0 && !b.runInFlight(queueChat)
	})
	if n := b.SweepCredentialWaits(ctx); n != 0 {
		t.Fatalf("a later sweep started it again (%d)", n)
	}
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs, want exactly 1", got)
	}
	if n := userTurns(t, conv, "summarise the sheet"); n != 1 {
		t.Fatalf("%d user turns, want the one saved message replayed", n)
	}
}

// Without the queue (flag off) a missing credential keeps today's path.
func TestCredentialWait_OffWithoutQueue(t *testing.T) {
	info := exclusivityChatInfo()
	info.LLMProvider = "ANTHROPIC"
	ctr := &countingFailContainer{}
	b := testBridgeWithContainer(t, &countingResolver{mockResolver: mockResolver{info: info}}, ctr)
	err := b.HandleChatMessage(context.Background(), "user-1", "chat-off", "hi", func(ws.ChatEvent) {})
	var kept *ws.MessageNotRun
	if errors.As(err, &kept) && kept.Code == notRunCredentialCode {
		t.Fatal("the credential gate ran without the queue enabled")
	}
	if ctr.starts.Load() != 1 {
		t.Fatalf("%d starts, want today's single attempt", ctr.starts.Load())
	}
}

func TestSplitAttachmentBlock(t *testing.T) {
	one := "look at this\n\nI've attached a file to this message. The path is relative to your working directory:\n\n- attachments/c/a1/pic.png"
	if text, files := splitAttachmentBlock(one); text != "look at this" || len(files) != 1 || files[0] != "attachments/c/a1/pic.png" {
		t.Fatalf("one: %q %v", text, files)
	}
	two := "I've attached 2 files to this message. The paths are relative to your working directory:\n\n- attachments/c/a1/x.pdf\n- attachments/c/a2/y.png"
	if _, files := splitAttachmentBlock(two); len(files) != 2 {
		t.Fatalf("two: %v", files)
	}
	for _, bad := range []string{
		"I've attached 3 files to this message. The paths are relative to your working directory:\n\n- attachments/a\n- attachments/b",
		"I've attached a file to this message. The path is relative to your working directory:\n\n- ../etc/passwd",
		"I've attached a file to this message. The path is relative to your working directory:\n\n- attachments/../../x",
		"text I've attached a file to this message. The path is relative to your working directory:\n\n- attachments/a",
	} {
		if _, files := splitAttachmentBlock(bad); files != nil {
			t.Fatalf("accepted %q: %v", bad, files)
		}
	}
}

// With the queue enabled but without the client's opt-in, a missing
// credential takes today's path exactly: the run is attempted, no wait.
func TestCredentialWait_OffWithoutClientOptIn(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	b, store, _, ctr, _ := queueBridge(t, info)
	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "hi", func(ws.ChatEvent) {})
	var kept *ws.MessageNotRun
	if errors.As(err, &kept) && kept.Code == notRunCredentialCode {
		t.Fatal("the credential gate ran without defer_on_missing_credential")
	}
	if ctr.starts.Load() != 1 {
		t.Fatalf("%d starts, want today's single attempt", ctr.starts.Load())
	}
	if waits, _ := store.ChatWaits(context.Background(), queueChat); len(waits) != 0 {
		t.Fatalf("a wait was recorded without the opt-in: %+v", waits)
	}
}

// A v5 send that cannot be kept for later starts no run while the model
// credential is missing, so no run approval is asked for a run that cannot
// start; it is asked when a later send really starts.
func TestCredentialWait_UnkeepableSendStartsNothing(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	info.Visibility = "group"
	b, store, _, ctr, _ := queueBridge(t, info)
	var events []ws.ChatEvent
	// A group chat answers only a line that names the agent.
	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "@"+info.AgentSlug+" hi", func(e ws.ChatEvent) { events = append(events, e) }, ws.ChatMessageOption{DeferOnMissingCredential: true})
	if !errors.Is(err, ErrModelCredentialMissing) {
		t.Fatalf("err = %v, events %+v", err, events)
	}
	if ctr.starts.Load() != 0 {
		t.Fatalf("%d runs started without a credential", ctr.starts.Load())
	}
	if waits, _ := store.ChatWaits(context.Background(), queueChat); len(waits) != 0 {
		t.Fatalf("an unkeepable send was kept waiting: %+v", waits)
	}
	said := false
	for _, e := range events {
		if m, ok := e.Metadata.(map[string]any); ok && e.Type == "error" && e.Content == credentialMissingNotStartedText && m["waiting_for_credential"] == false && m["code"] == notRunCredentialCode {
			said = true
		}
	}
	if !said {
		t.Fatalf("no not-started error: %+v", events)
	}
}

// A message kept waiting for a model credential names the untitled session,
// although no run starts.
func TestCredentialWait_KeptMessageTitlesTheSession(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	b, _, resolver, ctr, _ := queueBridge(t, info)
	_ = b.HandleChatMessage(context.Background(), "user-1", queueChat, "Confirm the order review in one sentence", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true})
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started without a credential")
	}
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	if len(resolver.titles) != 1 || resolver.titles[0] != "Confirm the order review in one sentence" {
		t.Fatalf("titles = %q", resolver.titles)
	}
}
