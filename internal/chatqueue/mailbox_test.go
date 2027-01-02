package chatqueue

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

// A chat starts one queued item at a time: while one is starting, a second
// claim of the same chat gets nothing, however many callers race for it, and
// the released item is claimed again before the one behind it.
func TestStore_ClaimNextIsSingleFlightPerChat(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	first, _ := s.Enqueue(ctx, "chat", "alice", "first", nil, 0)
	if _, err := s.Enqueue(ctx, "chat", "alice", "second", nil, 0); err != nil {
		t.Fatal(err)
	}
	var claimed atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			it, ok, err := s.ClaimNext(ctx, "chat")
			if err != nil {
				t.Error(err)
				return
			}
			if ok {
				claimed.Add(1)
				if it.ID != first.ID {
					t.Errorf("claimed %q before the first item", it.Content)
				}
			}
		}()
	}
	wg.Wait()
	if claimed.Load() != 1 {
		t.Fatalf("%d claims of one chat succeeded, want 1", claimed.Load())
	}
	if _, ok, _ := s.ClaimNext(ctx, "chat"); ok {
		t.Fatal("claimed the second item while the first was starting")
	}
	if err := s.Release(ctx, "chat", first.ID, StateQueued); err != nil {
		t.Fatal(err)
	}
	it, ok, err := s.ClaimNext(ctx, "chat")
	if err != nil || !ok || it.ID != first.ID {
		t.Fatalf("after release: %+v %v %v, want the first item again", it, ok, err)
	}
	// Another chat is not held by this one.
	if _, err := s.Enqueue(ctx, "other", "alice", "elsewhere", nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimNext(ctx, "other"); !ok {
		t.Fatal("a starting item in one chat held another chat")
	}
}

// A message of the chat that waits for a model credential goes first: the
// items queued behind it stay queued (not paused) and are not claimed until
// the wait ends. Other chats are not held.
func TestStore_CredentialWaitHoldsOnlyItsChat(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	if _, err := s.Enqueue(ctx, "chat", "alice", "behind the wait", nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(ctx, "other", "alice", "other chat", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.AddWait(ctx, Wait{ChatID: "chat", MessageID: "m1", UserID: "alice", AgentID: "agent"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimNext(ctx, "chat"); ok {
		t.Fatal("claimed an item ahead of the chat's credential wait")
	}
	if held, _ := s.HeldByCredentialWait(ctx, "chat"); !held {
		t.Fatal("chat not reported as held by its credential wait")
	}
	if _, ok, _ := s.ClaimNext(ctx, "other"); !ok {
		t.Fatal("a credential wait held another chat")
	}
	items, _ := s.List(ctx, "chat")
	if len(items) != 1 || items[0].State != StateQueued {
		t.Fatalf("item behind the wait: %+v, want it still queued", items)
	}
	if err := s.DeleteWait(ctx, "chat", "m1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimNext(ctx, "chat"); !ok {
		t.Fatal("not claimed after the wait ended")
	}
}

// The mailbox lists an agent's waiting chats by the time their first item
// was queued, oldest first, and leaves out a chat whose item is starting.
func TestStore_MailboxChatsOldestFirst(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return base }
	if _, err := s.Enqueue(ctx, "other", "alice", "queued first", nil, 0); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(time.Second) }
	if _, err := s.Enqueue(ctx, "chat", "alice", "queued second", nil, 0); err != nil {
		t.Fatal(err)
	}
	if chats, _ := s.MailboxChats(ctx, "agent", 10); len(chats) != 0 {
		t.Fatalf("chats %v wait in the mailbox before any was marked", chats)
	}
	// Marking order does not matter; queue time does.
	for _, chat := range []string{"chat", "other"} {
		if err := s.MarkAgentWait(ctx, chat, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	chats, err := s.MailboxChats(ctx, "agent", 10)
	if err != nil || len(chats) != 2 || chats[0] != "other" || chats[1] != "chat" {
		t.Fatalf("mailbox order: %v %v, want [other chat]", chats, err)
	}
	if agents, _ := s.MailboxAgents(ctx); len(agents) != 1 || agents[0] != "agent" {
		t.Fatalf("mailbox agents: %v", agents)
	}
	it, ok, _ := s.ClaimNext(ctx, "other")
	if !ok || it.AgentID != "agent" {
		t.Fatalf("claimed %+v, want the item to carry its agent", it)
	}
	if chats, _ := s.MailboxChats(ctx, "agent", 10); len(chats) != 1 || chats[0] != "chat" {
		t.Fatalf("mailbox with a starting chat: %v, want [chat]", chats)
	}
	if chats, _ := s.MailboxChats(ctx, "someone-else", 10); len(chats) != 0 {
		t.Fatalf("another agent's mailbox: %v", chats)
	}
}

// After a restart an item that waited for its agent stays queued (a claim in
// flight goes back to queued), so the server starts it on its own. A chat
// whose queue waited for its own interrupted run pauses as before, all of it.
func TestStore_RestartKeepsMailboxItemsQueued(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	a, _ := s.Enqueue(ctx, "other", "alice", "mailbox a", nil, 0)
	b, _ := s.Enqueue(ctx, "other", "alice", "mailbox b", nil, 0)
	if err := s.MarkAgentWait(ctx, "other", "agent"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimNext(ctx, "other"); !ok {
		t.Fatal("claim")
	}
	own, _ := s.Enqueue(ctx, "chat", "alice", "own run", nil, 0)
	if err := s.PauseAllAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.ID, b.ID} {
		if it, _ := s.Get(ctx, "other", id); it.State != StateQueued {
			t.Fatalf("mailbox item after restart: %+v, want queued", it)
		}
	}
	if it, _ := s.Get(ctx, "chat", own.ID); it.State != StatePaused {
		t.Fatalf("own-run item after restart: %+v, want paused", it)
	}
	// A chat mixing both pauses whole, so nothing overtakes the paused item.
	if _, err := s.Enqueue(ctx, "chat", "alice", "later", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkAgentWait(ctx, "chat", "agent"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE chat_queued_messages SET state='queued', agent_id='' WHERE id=?`, own.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseAllAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	items, _ := s.List(ctx, "chat")
	for _, it := range items {
		if it.State != StatePaused {
			t.Fatalf("mixed chat after restart: %+v, want all paused", items)
		}
	}
}

// The sender's own message id makes enqueueing idempotent per chat.
func TestStore_EnqueueDedupesClientMessageID(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	req := NewItem{ChatID: "chat", UserID: "alice", Content: "hello", ClientMessageID: "c-1"}
	first, existed, err := s.EnqueueItem(ctx, req)
	if err != nil || existed || first.ClientMessageID != "c-1" {
		t.Fatalf("first enqueue: %+v %v %v", first, existed, err)
	}
	var wg sync.WaitGroup
	var dup atomic.Int32
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			again, existed, err := s.EnqueueItem(ctx, req)
			if err != nil || !existed || again.ID != first.ID {
				t.Errorf("resend: %+v %v %v, want the item already queued", again, existed, err)
				return
			}
			dup.Add(1)
		}()
	}
	wg.Wait()
	if items, _ := s.List(ctx, "chat"); len(items) != 1 || dup.Load() != 6 {
		t.Fatalf("queue after resends: %+v", items)
	}
	// The id belongs to its sender: another person's same id is another
	// message, never deduplicated against this one.
	if bobs, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "bob", Content: "x", ClientMessageID: "c-1"}); err != nil || existed || bobs.ID == first.ID {
		t.Fatalf("another sender's same id: %+v %v %v, want a new item", bobs, existed, err)
	}
	// The same id in another chat is another message; no id never dedupes.
	if _, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "other", UserID: "alice", Content: "hello", ClientMessageID: "c-1"}); err != nil || existed {
		t.Fatalf("same id, other chat: %v %v", existed, err)
	}
	for range 2 {
		if _, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "no id"}); err != nil || existed {
			t.Fatalf("no id: %v %v", existed, err)
		}
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 4 {
		t.Fatalf("chat queue: %d items, want 4", len(items))
	}
	if _, _, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "x", ClientMessageID: string(make([]byte, 200))}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized id: %v", err)
	}
}

// WaitsForAgent sees a chat's queued and starting items marked for the
// agent, and stops once none is left (the ledger's chat demand uses it).
func TestStore_WaitsForAgent(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	it, err := s.Enqueue(ctx, "chat", "alice", "q", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if waits, _ := s.WaitsForAgent(ctx, "chat", "agent"); waits {
		t.Fatal("an unmarked chat waits for the agent")
	}
	if err := s.MarkAgentWait(ctx, "chat", "agent"); err != nil {
		t.Fatal(err)
	}
	if waits, err := s.WaitsForAgent(ctx, "chat", "agent"); err != nil || !waits {
		t.Fatalf("marked chat: %v %v, want waiting", waits, err)
	}
	if waits, _ := s.WaitsForAgent(ctx, "chat", "other-agent"); waits {
		t.Fatal("the chat waits for another agent")
	}
	if _, ok, _ := s.ClaimNext(ctx, "chat"); !ok {
		t.Fatal("claim")
	}
	if waits, _ := s.WaitsForAgent(ctx, "chat", "agent"); !waits {
		t.Fatal("a starting item stopped waiting")
	}
	if err := s.Delete(ctx, "chat", it.ID); err != nil {
		t.Fatal(err)
	}
	if waits, _ := s.WaitsForAgent(ctx, "chat", "agent"); waits {
		t.Fatal("a drained chat still waits")
	}
}

// A mailbox item that won its agent clears the chat's marks before it is
// saved. If the process dies after the save and before the row is deleted,
// the restart must not run it a second time: the unmarked starting row and
// the items behind it pause, like a queue behind an interrupted run (B4).
func TestStore_RestartPausesMailboxItemThatWonItsAgent(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	first, _ := s.Enqueue(ctx, "chat", "alice", "won the agent", nil, 0)
	second, _ := s.Enqueue(ctx, "chat", "alice", "behind it", nil, 0)
	if err := s.MarkAgentWait(ctx, "chat", "agent"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimNext(ctx, "chat"); !ok {
		t.Fatal("claim")
	}
	if err := s.ClearAgentWait(ctx, "chat"); err != nil {
		t.Fatal(err)
	}
	if waits, _ := s.WaitsForAgent(ctx, "chat", "agent"); waits {
		t.Fatal("the chat still waits for its agent after it won it")
	}
	if err := s.PauseAllAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{first.ID, second.ID} {
		if it, _ := s.Get(ctx, "chat", id); it.State != StatePaused {
			t.Fatalf("item after restart: %+v, want paused (no automatic rerun)", it)
		}
	}
	if agents, _ := s.MailboxAgents(ctx); len(agents) != 0 {
		t.Fatalf("mailbox after restart lists %v, want nothing to wake", agents)
	}
}

// Concurrent first sends of one client id race to the insert: exactly one
// creates the item, the others find it (the unique-index fallback), and no
// caller sees a raw constraint error.
func TestStore_EnqueueClientMessageIDConcurrentFirstSend(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	req := NewItem{ChatID: "chat", UserID: "alice", Content: "hello", ClientMessageID: "c-race"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var created atomic.Int32
	ids := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			it, existed, err := s.EnqueueItem(ctx, req)
			if err != nil {
				t.Errorf("concurrent first send: %v", err)
				return
			}
			if !existed {
				created.Add(1)
			}
			ids <- it.ID
		}()
	}
	close(start)
	wg.Wait()
	close(ids)
	var first string
	for id := range ids {
		if first == "" {
			first = id
		} else if id != first {
			t.Fatalf("two items for one client id: %s and %s", first, id)
		}
	}
	if created.Load() != 1 {
		t.Fatalf("%d sends created the item, want 1", created.Load())
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 1 {
		t.Fatalf("queue: %+v, want one item", items)
	}
}

// F6: after a chat's run ends successfully its queued items join the agent's
// mailbox. Only queued rows are marked (a starting row may already be saved),
// paused rows stay out of the mailbox, and ChatAgentWait names the agent.
func TestStore_MarkQueuedForAgentMarksQueuedRowsOnly(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	if marked, err := s.MarkQueuedForAgent(ctx, "chat", "agent"); err != nil || marked {
		t.Fatalf("empty chat: marked=%v err=%v, want nothing marked", marked, err)
	}
	starting, err := s.Enqueue(ctx, "chat", "alice", "starting", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := s.Enqueue(ctx, "chat", "alice", "queued", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := s.Enqueue(ctx, "other", "alice", "paused", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PauseChat(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimNext(ctx, "chat"); !ok {
		t.Fatal("claim")
	}
	if agent, _ := s.ChatAgentWait(ctx, "chat"); agent != "" {
		t.Fatalf("unmarked chat waits for %q", agent)
	}
	if marked, err := s.MarkQueuedForAgent(ctx, "chat", "agent"); err != nil || !marked {
		t.Fatalf("mark: marked=%v err=%v", marked, err)
	}
	if marked, _ := s.MarkQueuedForAgent(ctx, "other", "agent"); marked {
		t.Fatal("a paused row was handed to the mailbox")
	}
	if it, _ := s.Get(ctx, "chat", starting.ID); it.AgentID != "" {
		t.Fatalf("starting row marked: %+v", it)
	}
	if it, _ := s.Get(ctx, "chat", queued.ID); it.AgentID != "agent" {
		t.Fatalf("queued row not marked: %+v", it)
	}
	if it, _ := s.Get(ctx, "other", paused.ID); it.AgentID != "" {
		t.Fatalf("paused row marked: %+v", it)
	}
	if agent, err := s.ChatAgentWait(ctx, "chat"); err != nil || agent != "agent" {
		t.Fatalf("chat agent wait: %q %v", agent, err)
	}
	if _, err := s.MarkQueuedForAgent(ctx, "chat", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no agent: %v, want ErrInvalid", err)
	}
}

// F6: a chat's queued item yields to another chat of the agent that waits in
// the mailbox with an older message, and only to such a chat.
func TestStore_OlderChatWaits(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) { s.now = func() time.Time { return base.Add(d) } }
	at(0)
	if _, err := s.Enqueue(ctx, "other", "alice", "waits since 10:00", nil, 0); err != nil {
		t.Fatal(err)
	}
	at(time.Second)
	if _, err := s.Enqueue(ctx, "chat", "alice", "queued at 10:00:01", nil, 0); err != nil {
		t.Fatal(err)
	}
	if older, _ := s.OlderChatWaits(ctx, "agent", "chat"); older {
		t.Fatal("an unmarked chat counted as waiting in the mailbox")
	}
	if err := s.MarkAgentWait(ctx, "other", "agent"); err != nil {
		t.Fatal(err)
	}
	if older, err := s.OlderChatWaits(ctx, "agent", "chat"); err != nil || !older {
		t.Fatalf("older waiting chat not seen: %v %v", older, err)
	}
	if older, _ := s.OlderChatWaits(ctx, "other-agent", "chat"); older {
		t.Fatal("another agent's mailbox held this chat")
	}
	if older, _ := s.OlderChatWaits(ctx, "agent", "other"); older {
		t.Fatal("the oldest chat was told to yield")
	}
	// A chat whose item is already starting is being served: no yield to it.
	if _, ok, _ := s.ClaimNext(ctx, "other"); !ok {
		t.Fatal("claim")
	}
	if older, _ := s.OlderChatWaits(ctx, "agent", "chat"); older {
		t.Fatal("yielded to a chat whose item is already starting")
	}
}

func TestMailboxSameMillisecondPreservesEnqueueOrder(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := t.Context()
	s.now = func() time.Time { return time.Unix(12345, 0) }
	for _, id := range []string{"other", "chat"} {
		if _, err := s.Enqueue(ctx, id, "alice", "message", nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkAgentWait(ctx, id, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	var name, path string
	var seq int
	if err := s.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = NewStore(reopened.DB)
	chats, err := s.MailboxChats(ctx, "agent", 2)
	if err != nil || len(chats) != 2 || chats[0] != "other" {
		t.Errorf("want insertion order [other chat], got %v %v", chats, err)
	}
	for _, id := range []string{"other", "chat"} {
		older, err := s.OlderChatWaits(ctx, "agent", id)
		if err != nil || older != (id == "chat") {
			t.Errorf("older than %s: %v %v", id, older, err)
		}
	}

	first, ok, err := s.ClaimNext(ctx, "other")
	if err != nil || !ok {
		t.Fatalf("claim first: %v %v", ok, err)
	}
	if err := s.DeleteSaved(ctx, "other", first.ID, "saved-first"); err != nil {
		t.Fatal(err)
	}
	chats, err = s.MailboxChats(ctx, "agent", 2)
	if err != nil || len(chats) != 1 || chats[0] != "chat" {
		t.Fatalf("remaining chats %v %v", chats, err)
	}
	if older, err := s.OlderChatWaits(ctx, "agent", "chat"); err != nil || older {
		t.Fatalf("already released chat still ahead: %v %v", older, err)
	}
}

// The minute is the queue's, not one message's: a message put back just now
// keeps the chat out, however long the ones behind it have waited.
func TestUnmarkedQueuedChats_CountsFromTheLastChangeOfTheQueue(t *testing.T) {
	ctx := context.Background()
	s := NewStore(queueTestDB(t))
	now := time.Now()
	s.now = func() time.Time { return now }
	for _, text := range []string{"first", "second"} {
		if _, err := s.Enqueue(ctx, "chat", "alice", text, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(2 * time.Minute)
	first, ok, err := s.ClaimNext(ctx, "chat")
	if err != nil || !ok {
		t.Fatalf("claim first: %v %v", ok, err)
	}
	if err := s.Release(ctx, "chat", first.ID, StateQueued); err != nil {
		t.Fatal(err)
	}
	if got, err := s.UnmarkedQueuedChats(ctx, time.Minute, 10); err != nil || len(got) != 0 {
		t.Fatalf("just put back: %v, %v, want none", got, err)
	}
	now = now.Add(2 * time.Minute)
	if got, err := s.UnmarkedQueuedChats(ctx, time.Minute, 10); err != nil || !slices.Equal(got, []string{"chat"}) {
		t.Fatalf("left behind: %v, %v, want [chat]", got, err)
	}
}

// UnmarkedQueuedChats names chats MailboxAgents cannot see, but none whose
// queue is held, paused, marked for an agent or has just changed.
func TestUnmarkedQueuedChats(t *testing.T) {
	ctx := context.Background()
	s := NewStore(queueTestDB(t))
	now := time.Now()
	s.now = func() time.Time { return now }
	check := func(when string, want ...string) {
		t.Helper()
		got, err := s.UnmarkedQueuedChats(ctx, time.Minute, 10)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s: %v, %v, want %v", when, got, err, want)
		}
	}
	for _, chat := range []string{"chat", "chat", "other"} {
		if _, err := s.Enqueue(ctx, chat, "alice", "hi", nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	check("just queued")
	now = now.Add(2 * time.Minute)
	check("left behind", "chat", "other")
	if _, err := s.MarkQueuedForAgent(ctx, "other", "agent"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	check("other waits for its agent", "chat")
	it, ok, err := s.ClaimNext(ctx, "chat")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	check("an item is starting")
	if err := s.Release(ctx, "chat", it.ID, StatePaused); err != nil {
		t.Fatal(err)
	}
	check("one is paused, one is left", "chat")
	if err := s.AddWait(ctx, Wait{ChatID: "chat", MessageID: "m1", UserID: "alice", AgentID: "agent"}); err != nil {
		t.Fatal(err)
	}
	check("a credential wait holds the queue")
	if err := s.DeleteWait(ctx, "chat", "m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PauseChat(ctx, "chat"); err != nil {
		t.Fatal(err)
	}
	check("paused")
}
