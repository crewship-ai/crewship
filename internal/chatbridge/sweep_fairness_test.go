package chatbridge

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A wait whose agent never gets a credential ends after credentialWaitMaxAge
// with a note in the chat, instead of staying forever.
func TestCredentialWait_ExpiresWithNote(t *testing.T) {
	prev := credentialWaitMaxAge
	credentialWaitMaxAge = time.Nanosecond
	t.Cleanup(func() { credentialWaitMaxAge = prev })
	info := queueChatInfo()
	info.Credentials = nil
	b, store, _, ctr, conv := queueBridge(t, info)
	ctx := context.Background()
	if err := b.HandleChatMessage(ctx, "user-1", queueChat, "summarise", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true}); err == nil {
		t.Fatal("send without a credential ran")
	}
	if waits, _ := store.ChatWaits(ctx, queueChat); len(waits) != 1 {
		t.Fatalf("waits %+v", waits)
	}
	time.Sleep(10 * time.Millisecond)
	b.SweepCredentialWaits(ctx)
	if waits, _ := store.ChatWaits(ctx, queueChat); len(waits) != 0 {
		t.Fatalf("an expired wait stayed: %+v", waits)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("an expired wait ran")
	}
	msgs, _ := conv.Read(ctx, queueChat, 0, 200)
	noted := false
	for _, m := range msgs {
		if m.Role == conversation.RoleSystem && m.Content == credentialWaitExpiredText {
			noted = true
		}
	}
	if !noted {
		t.Fatal("no note that the message will not be answered")
	}
}

// A wait left waiting is marked checked, so the next sweep reads other waits
// first.
func TestCredentialWait_SweepMarksChecked(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	b, store, _, _, _ := queueBridge(t, info)
	ctx := context.Background()
	if err := b.HandleChatMessage(ctx, "user-1", queueChat, "first", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true}); err == nil {
		t.Fatal("send without a credential ran")
	}
	b.SweepCredentialWaits(ctx)
	// A second wait, never checked, now comes first.
	if err := store.AddWait(ctx, chatqueue.Wait{ChatID: queueChat, MessageID: "later", UserID: "user-1", AgentID: info.AgentID}); err != nil {
		t.Fatal(err)
	}
	waits, err := store.WaitingWaits(ctx, 1)
	if err != nil || len(waits) != 1 || waits[0].MessageID != "later" {
		t.Fatalf("checked wait still first: %+v %v", waits, err)
	}
}

// The chat card's send of the answer got queued while the asking run still
// streamed; the server's follow-up must not queue the same answer again.
func TestAskFollowup_CardSendQueuedIsNotDuplicated(t *testing.T) {
	shortAskGrace(t)
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	text := AskAnswerMessage("Who should call?", "Jana")
	if _, err := store.Enqueue(ctx, queueChat, "user-1", text, nil, 0); err != nil {
		t.Fatal(err)
	}
	// Keep the queued card send from draining before the sweep looks.
	if _, err := store.PauseChat(ctx, queueChat); err != nil {
		t.Fatal(err)
	}
	if err := b.AskAnswered(ctx, queueChat, "esc-q", "user-1", "user-1", "Who should call?", "Jana", nil, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * askFollowupGrace)
	b.SweepAskFollowups(ctx)
	if items, _ := store.List(ctx, queueChat); len(items) != 1 {
		t.Fatalf("%d queued items, want only the card's send", len(items))
	}
	if state, _ := store.AskFollowupState(ctx, "esc-q"); state != chatqueue.AskFollowupDelivered {
		t.Fatalf("follow-up state %q, want delivered", state)
	}
}
