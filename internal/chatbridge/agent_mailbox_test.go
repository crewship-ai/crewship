package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

func chatUserTurns(conv *conversation.Store, chatID, content string) int {
	msgs, _ := conv.Read(context.Background(), chatID, 0, 200)
	n := 0
	for _, m := range msgs {
		if m.Role == conversation.RoleUser && (content == "" || m.Content == content) {
			n++
		}
	}
	return n
}

// optIn is a send from a client that understands message_queued (Chat v5
// queue_if_busy). Only such sends enter the mailbox.
var optIn = ws.ChatMessageOption{QueueIfBusy: true}

// T-F01 (serial mailbox): while the agent runs elsewhere, opted-in sends from
// five different chats of that agent are accepted into each chat's durable
// queue instead of being refused. Once the agent is free each one runs in its
// own chat, and nothing is saved or run while the agent is busy.
func TestAgentMailbox_BusyAgentQueuesSendsFromManyChats(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	for i := 1; i <= 5; i++ {
		chat := fmt.Sprintf("chat-m%d", i)
		err := b.HandleChatMessage(ctx, "user-1", chat, "question "+chat, func(ws.ChatEvent) {}, optIn)
		var queued *ws.MessageQueued
		if !errors.As(err, &queued) || queued.ItemID == "" || queued.Position != 1 {
			t.Fatalf("%s busy send: %v, want it queued", chat, err)
		}
		if errors.Is(err, ws.ErrAgentBusy) {
			t.Fatalf("%s busy send reported agent_busy", chat)
		}
	}
	for i := 1; i <= 5; i++ {
		chat := fmt.Sprintf("chat-m%d", i)
		items, _ := store.List(ctx, chat)
		if len(items) != 1 || items[0].Content != "question "+chat || items[0].State != chatqueue.StateQueued {
			t.Fatalf("%s queue: %+v", chat, items)
		}
		if chatUserTurns(conv, chat, "") != 0 {
			t.Fatalf("%s: a queued message was saved while the agent was busy", chat)
		}
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started while the agent was busy")
	}
	b.AgentRunLock().End("agent-1")
	for i := 1; i <= 5; i++ {
		chat := fmt.Sprintf("chat-m%d", i)
		waitFor(t, chat+" to run its own message", func() bool {
			items, _ := store.List(ctx, chat)
			return chatUserTurns(conv, chat, "question "+chat) == 1 && len(items) == 0
		})
		if chatUserTurns(conv, chat, "") != 1 {
			t.Fatalf("%s holds another chat's message", chat)
		}
	}
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
	if got := ctr.starts.Load(); got != 5 {
		t.Fatalf("%d runs started, want 5", got)
	}
}

// Within one chat the mailbox keeps the order the person sent in.
func TestAgentMailbox_KeepsChatOrder(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	for _, text := range []string{"first", "second", "third"} {
		var queued *ws.MessageQueued
		if err := b.HandleChatMessage(ctx, "user-1", "chat-m1", text, func(ws.ChatEvent) {}, optIn); !errors.As(err, &queued) {
			t.Fatalf("%s: %v", text, err)
		}
	}
	items, _ := store.List(ctx, "chat-m1")
	if len(items) != 3 || items[0].Content != "first" || items[1].Content != "second" || items[2].Content != "third" {
		t.Fatalf("queue order: %+v", items)
	}
}

// A group chat's busy send that mentions the agent is queued, not dropped.
func TestAgentMailbox_GroupChatBusySendIsQueued(t *testing.T) {
	info := queueChatInfo()
	info.Visibility = "group"
	b, store, _, _, conv := queueBridge(t, info)
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "@test-agent hello", func(ws.ChatEvent) {}, optIn)
	var queued *ws.MessageQueued
	if !errors.As(err, &queued) {
		t.Fatalf("group busy send: %v, want it queued", err)
	}
	items, _ := store.List(ctx, queueChat)
	if len(items) != 1 || items[0].Content != "@test-agent hello" {
		t.Fatalf("group queue: %+v", items)
	}
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the group message to run", func() bool { return chatUserTurns(conv, queueChat, "@test-agent hello") == 1 })
}

// A full queue keeps today's explicit refusal: the private chat keeps the
// message as not run with agent_busy.
func TestAgentMailbox_FullQueueRefuses(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	for i := 0; i < chatqueue.MaxQueuedPerChat; i++ {
		if _, err := store.Enqueue(ctx, queueChat, "user-1", fmt.Sprintf("old %d", i), nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "one more", func(ws.ChatEvent) {}, optIn)
	var queued *ws.MessageQueued
	var kept *ws.MessageNotRun
	if errors.As(err, &queued) || !errors.Is(err, ws.ErrAgentBusy) || !errors.As(err, &kept) || kept.Code != "agent_busy" {
		t.Fatalf("full queue: %v, want the agent_busy refusal that keeps the message", err)
	}
}

// Sends that are checked again on run (metadata) keep today's refusal.
func TestAgentMailbox_MetadataSendKeepsRefusal(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "x", func(ws.ChatEvent) {}, ws.ChatMessageOption{QueueIfBusy: true, Metadata: map[string]any{"page": "p"}})
	var queued *ws.MessageQueued
	if errors.As(err, &queued) || !errors.Is(err, ws.ErrAgentBusy) {
		t.Fatalf("metadata send: %v, want agent_busy", err)
	}
	if items, _ := store.List(ctx, queueChat); len(items) != 0 {
		t.Fatalf("metadata send queued: %+v", items)
	}
}

// A send without the opt-in (CLI `crewship run`, older UIs, REST) keeps the
// agent_busy refusal it relies on (#2416): the message is kept as not run and
// nothing is queued, so it never runs later without an audience.
func TestAgentMailbox_NoOptInKeepsAgentBusy(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "legacy send", func(ws.ChatEvent) {})
	var queued *ws.MessageQueued
	var kept *ws.MessageNotRun
	if errors.As(err, &queued) || !errors.Is(err, ws.ErrAgentBusy) || !errors.As(err, &kept) || kept.Code != "agent_busy" {
		t.Fatalf("legacy busy send: %v, want the agent_busy refusal that keeps the message", err)
	}
	if items, _ := store.List(ctx, queueChat); len(items) != 0 {
		t.Fatalf("a send without the opt-in was queued: %+v", items)
	}
	b.AgentRunLock().End("agent-1")
	if chatUserTurns(conv, queueChat, "legacy send") != 1 {
		t.Fatal("the refused message must stay saved as not run")
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a refused send started a run")
	}
}

// chats/start sends through ws.Hub.SubmitChatMessage. An opted-in first send
// to a busy agent is answered as queued (a success with the item id), never
// as a failure the caller would retry into a second queue item.
func TestAgentMailbox_SubmitThroughHubAnswersQueued(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	hub := ws.NewHub(slog.Default(), b, ws.NopValidatorForTests, ws.NopSessionsForTests)
	res, err := hub.SubmitChatMessage(ctx, "user-1", queueChat, "first question", ws.ChatMessageOption{QueueIfBusy: true})
	if err != nil || !res.Queued || res.QueuedItemID == "" || res.MessageID != "" {
		t.Fatalf("submit to a busy agent: res=%+v err=%v, want queued", res, err)
	}
	items, _ := store.List(ctx, queueChat)
	if len(items) != 1 || items[0].ID != res.QueuedItemID {
		t.Fatalf("queue: %+v, want the answered item", items)
	}
}
