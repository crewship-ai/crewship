package chatbridge

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/ws"
)

// broadcastCountHost counts queue_updated announcements.
type broadcastCountHost struct{ broadcasts atomic.Int32 }

func (h *broadcastCountHost) BeginSessionRun(string) ws.SessionRun { return nopSessionRun{} }
func (h *broadcastCountHost) RegisterServerRun(string, string, context.CancelFunc) (func(error), bool) {
	return func(error) {}, true
}
func (h *broadcastCountHost) ServerRunContext() context.Context { return context.Background() }
func (h *broadcastCountHost) BroadcastChannel(_, _, eventType string, _ any) {
	if eventType == ws.QueueUpdatedEventType {
		h.broadcasts.Add(1)
	}
}

func optInWithID(id string) ws.ChatMessageOption {
	return ws.ChatMessageOption{QueueIfBusy: true, ClientMessageID: id}
}

func mustQueue(t *testing.T, err error) *ws.MessageQueued {
	t.Helper()
	var queued *ws.MessageQueued
	if !errors.As(err, &queued) || queued.ItemID == "" {
		t.Fatalf("send: %v, want it queued", err)
	}
	return queued
}

// mustDuplicate is the answer to a send that repeated an accepted id.
func mustDuplicate(t *testing.T, err error, status string) *ws.MessageAlreadyAccepted {
	t.Helper()
	var dup *ws.MessageAlreadyAccepted
	if !errors.As(err, &dup) {
		t.Fatalf("send: %v, want the duplicate answer", err)
	}
	if dup.Status != status {
		t.Fatalf("duplicate answer %+v, want status %s", dup, status)
	}
	return dup
}

// T-F01 lost ack: a send to an agent busy elsewhere is queued; its
// message_queued ack is lost and the client sends the same message with the
// same client_message_id again. The retry answers the same item without a
// new announcement, and once the agent is free the message runs once.
func TestClientMessageID_LostAckRetryQueuesOnceAndRunsOnce(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	host := &broadcastCountHost{}
	b.SetChatQueue(store, host)
	ctx := context.Background()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	first := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "only once", func(ws.ChatEvent) {}, optInWithID("cm-1")))
	announced := host.broadcasts.Load()
	retry := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "only once", func(ws.ChatEvent) {}, optInWithID("cm-1")), ws.AcceptedStatusQueued)
	if retry.QueuedItemID != first.ItemID || retry.Position != first.Position || retry.ClientMessageID != "cm-1" {
		t.Fatalf("retry answered %+v, want the first item %+v", retry, first)
	}
	if got := host.broadcasts.Load(); got != announced {
		t.Fatalf("the retry announced the queue again (%d → %d)", announced, got)
	}
	items, _ := store.List(ctx, "chat-m1")
	if len(items) != 1 || items[0].ClientMessageID != "cm-1" {
		t.Fatalf("queue after the retry: %+v, want one item", items)
	}
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the message to run", func() bool {
		items, _ := store.List(ctx, "chat-m1")
		return chatUserTurns(conv, "chat-m1", "only once") == 1 && len(items) == 0
	})
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs started, want 1", got)
	}
	if got := chatUserTurns(conv, "chat-m1", "only once"); got != 1 {
		t.Fatalf("%d transcript turns, want 1", got)
	}
}

// The retry may arrive when the agent is already free but the item has not
// run (it waits paused, or the wake has not claimed it yet). It must answer
// the queued item, not run the message beside it.
func TestClientMessageID_RetryWhileItemWaitsDoesNotRunASecondCopy(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	first := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "hold me", func(ws.ChatEvent) {}, optInWithID("cm-2")))
	if _, err := store.PauseChat(ctx, "chat-m1"); err != nil {
		t.Fatal(err)
	}
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })

	retry := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "hold me", func(ws.ChatEvent) {}, optInWithID("cm-2")), ws.AcceptedStatusQueued)
	if retry.QueuedItemID != first.ItemID {
		t.Fatalf("retry answered item %s, want %s", retry.QueuedItemID, first.ItemID)
	}
	if got := ctr.starts.Load(); got != 0 {
		t.Fatalf("the retry started %d runs", got)
	}
	if got := chatUserTurns(conv, "chat-m1", ""); got != 0 {
		t.Fatalf("the retry saved %d turns", got)
	}
	if items, _ := store.List(ctx, "chat-m1"); len(items) != 1 || items[0].State != chatqueue.StatePaused {
		t.Fatalf("queue: %+v, want the one paused item", items)
	}
}

// The same path while the chat itself has a live run (EnqueueIfBusy).
func TestClientMessageID_ChatBusyRetryAnswersSameItem(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	host := &broadcastCountHost{}
	b.SetChatQueue(store, host)
	ctx := context.Background()
	b.tryMarkRunStart(queueChat)
	defer b.markRunEnd(queueChat)
	first, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, "after this run", optInWithID("cm-3"))
	if err != nil || first == nil {
		t.Fatalf("enqueue: %+v %v", first, err)
	}
	announced := host.broadcasts.Load()
	retry, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, "after this run", optInWithID("cm-3"))
	if retry != nil {
		t.Fatalf("retry queued %+v again", retry)
	}
	if dup := mustDuplicate(t, err, ws.AcceptedStatusQueued); dup.QueuedItemID != first.ItemID {
		t.Fatalf("retry answered %+v, want %+v", dup, first)
	}
	if got := host.broadcasts.Load(); got != announced {
		t.Fatalf("the retry announced the queue again (%d → %d)", announced, got)
	}
	if items, _ := store.List(ctx, queueChat); len(items) != 1 {
		t.Fatalf("queue: %+v, want one item", items)
	}
}

// Without an id every send is its own message, as before.
func TestClientMessageID_SendsWithoutIDStayDistinct(t *testing.T) {
	b, store, _, ctr, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	release := holdFailingMailbox(t, b, ctr, "chat-m1")
	a := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "same text", func(ws.ChatEvent) {}, optIn))
	c := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "same text", func(ws.ChatEvent) {}, optIn))
	if a.ItemID == c.ItemID {
		t.Fatal("two sends without an id became one item")
	}
	if items, err := store.List(ctx, "chat-m1"); err != nil || len(items) != 2 {
		t.Fatalf("queue: %+v, %v, want two items", items, err)
	}
	release()
	if items, err := store.List(ctx, "chat-m1"); err != nil || len(items) != 1 || items[0].ID != c.ItemID || items[0].State != chatqueue.StatePaused {
		t.Fatalf("after release: %+v, %v, want second item paused", items, err)
	}
}

// echoHost is a host that records the events of server-started runs.
type echoHost struct {
	broadcastCountHost
	mu     sync.Mutex
	events []ws.ChatEvent
}

type echoRun struct{ host *echoHost }

func (h *echoHost) BeginSessionRun(string) ws.SessionRun { return echoRun{h} }
func (r echoRun) Emit(ev ws.ChatEvent) {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	r.host.events = append(r.host.events, ev)
}
func (echoRun) End() {}

// A message that waited in the queue names its send too, and one queued
// without an id names none.
func TestClientMessageID_QueuedMessageNamesItsSend(t *testing.T) {
	for _, id := range []string{"cm-queued", ""} {
		b, store, _, _, conv := queueBridge(t, queueChatInfo())
		host := &echoHost{}
		b.SetChatQueue(store, host)
		b.AgentRunLock().TryStart("agent-1")
		item := mustQueue(t, b.HandleChatMessage(context.Background(), "user-1", "chat-m1", "later", func(ws.ChatEvent) {}, optInWithID(id)))
		b.AgentRunLock().End("agent-1")
		waitFor(t, "the message to run", func() bool { return chatUserTurns(conv, "chat-m1", "later") == 1 })
		var metadata map[string]any
		waitFor(t, "its echo", func() bool {
			host.mu.Lock()
			defer host.mu.Unlock()
			for _, ev := range host.events {
				if ev.Type == "user_message" {
					metadata, _ = ev.Metadata.(map[string]any)
				}
			}
			return metadata != nil
		})
		waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
		got, named := metadata["client_message_id"]
		if metadata["queue_item_id"] != item.ItemID || named != (id != "") || (named && got != id) {
			t.Fatalf("queued as %q: echo %v, want item %s and that id", id, metadata, item.ItemID)
		}
	}
}

// The id of a queued message was accepted when it was queued. Its own run
// carries it again and must not take itself for a repeat: it runs, once, by
// itself, after it had to go back to waiting, and on "Send now". A repeat of
// the send after that runs nothing.
func TestClientMessageID_QueuedMessageRunsOnce(t *testing.T) {
	for _, how := range []string{"by itself", "goes back", "send now"} {
		b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
		b.SetChatQueue(store, &echoHost{})
		ctx := context.Background()
		b.AgentRunLock().TryStart("agent-1")
		queued := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "run me", func(ws.ChatEvent) {}, optInWithID("cm-run")))
		if how == "goes back" {
			// Claimed while the agent still works elsewhere.
			item, ok, err := store.ClaimNext(ctx, "chat-m1")
			if err != nil || !ok || item.ClientMessageID != "cm-run" {
				t.Fatalf("claim: %+v %v %v", item, ok, err)
			}
			b.runClaimedItem(item)
			if items, _ := store.List(ctx, "chat-m1"); len(items) != 1 || ctr.starts.Load() != 0 {
				t.Fatalf("a claim of a busy agent left %+v and %d runs", items, ctr.starts.Load())
			}
		}
		if how == "send now" {
			// As after Stop: nothing starts by itself.
			b.pauseQueue("chat-m1")
			b.AgentRunLock().End("agent-1")
			// The free agent's own wake may take the message first; then this
			// starts nothing itself.
			if _, err := b.SendQueuedNow(ctx, "chat-m1", queued.ItemID, "user-1"); err != nil {
				t.Fatalf("send now: %v", err)
			}
			_, _ = b.SendQueuedNow(ctx, "chat-m1", queued.ItemID, "user-1")
		} else {
			b.AgentRunLock().End("agent-1")
		}
		b.WakeAgentMailbox("agent-1")
		waitFor(t, "the message to run", func() bool {
			items, _ := store.List(ctx, "chat-m1")
			return len(items) == 0 && ctr.starts.Load() > 0 && !b.AgentRunLock().InFlight("agent-1")
		})
		mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "run me", func(ws.ChatEvent) {}, optInWithID("cm-run")), ws.AcceptedStatusSaved)
		if runs, turns := ctr.starts.Load(), chatUserTurns(conv, "chat-m1", "run me"); runs != 1 || turns != 1 {
			t.Fatalf("%s: %d runs and %d saved messages, want 1 and 1", how, runs, turns)
		}
	}
}

// overtakenHost lets something else happen while a queue change is announced,
// once, when it is set.
type overtakenHost struct {
	echoHost
	during atomic.Pointer[func()]
}

func (h *overtakenHost) BroadcastChannel(prefix, id, eventType string, payload any) {
	if eventType == ws.QueueUpdatedEventType {
		if during := h.during.Swap(nil); during != nil {
			(*during)()
		}
	}
	h.echoHost.BroadcastChannel(prefix, id, eventType, payload)
}

// "Send now" announces the queue before it claims the message. The mailbox of
// the agent that has just become free may claim it in between. "Send now" then
// starts nothing and is no error, and the message still runs once.
func TestClientMessageID_SendNowOvertakenByTheMailboxRunsOnce(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	host := &overtakenHost{}
	b.SetChatQueue(store, host)
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	queued := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "run me", func(ws.ChatEvent) {}, optInWithID("cm-run")))
	b.pauseQueue("chat-m1")
	b.AgentRunLock().End("agent-1")
	mailboxFirst := func() {
		b.WakeAgentMailbox("agent-1")
		waitFor(t, "the mailbox to take the message", func() bool {
			item, err := store.Get(ctx, "chat-m1", queued.ItemID)
			return errors.Is(err, chatqueue.ErrNotFound) || item.State == chatqueue.StateStarting
		})
	}
	host.during.Store(&mailboxFirst)
	if started, err := b.SendQueuedNow(ctx, "chat-m1", queued.ItemID, "user-1"); err != nil || started {
		t.Fatalf("send now after the mailbox: started %v, %v", started, err)
	}
	_, _ = b.SendQueuedNow(ctx, "chat-m1", queued.ItemID, "user-1")
	waitFor(t, "the message to run", func() bool {
		items, _ := store.List(ctx, "chat-m1")
		return len(items) == 0 && ctr.starts.Load() > 0 && !b.AgentRunLock().InFlight("agent-1")
	})
	mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-m1", "run me", func(ws.ChatEvent) {}, optInWithID("cm-run")), ws.AcceptedStatusSaved)
	if runs, turns := ctr.starts.Load(), chatUserTurns(conv, "chat-m1", "run me"); runs != 1 || turns != 1 {
		t.Fatalf("%d runs and %d saved messages, want 1 and 1", runs, turns)
	}
}

// The saved message names the send it came from, so the sender's tab knows its
// own message from one the same person sent in another tab.
func TestClientMessageID_SavedMessageNamesItsSend(t *testing.T) {
	for _, id := range []string{"cm-echo", ""} {
		b, _, _, _, _ := queueBridge(t, queueChatInfo())
		var names []any
		_ = b.HandleChatMessage(context.Background(), "user-1", "chat-m1", "hello", func(ev ws.ChatEvent) {
			if ev.Type == "user_message" {
				metadata, _ := ev.Metadata.(map[string]any)
				names = append(names, metadata["client_message_id"])
			}
		}, optInWithID(id))
		var want any
		if id != "" {
			want = id
		}
		if len(names) != 1 || names[0] != want {
			t.Fatalf("send %q: user_message names %v, want [%v]", id, names, want)
		}
	}
}
