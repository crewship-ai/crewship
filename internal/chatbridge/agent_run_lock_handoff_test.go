package chatbridge

import (
	"context"
	"testing"
	"time"
)

// A release by an Acquire holder (a pipeline step, an owned assignment)
// goes to a waiting chat first: the holder's next Acquire waits until the
// chat took the agent and ended, or the mailbox gave the release back.
func TestAgentRunLock_AcquireReleaseIsHandedToWaitingChat(t *testing.T) {
	l := NewAgentRunLock()
	l.SetMailboxWaiting(func(string) bool { return true })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !l.Acquire(ctx, "a") {
		t.Fatal("first Acquire")
	}
	l.End("a")
	got := make(chan bool, 1)
	go func() { got <- l.Acquire(ctx, "a") }()
	select {
	case <-got:
		t.Fatal("the routine's next Acquire took a release reserved for the waiting chat")
	case <-time.After(50 * time.Millisecond):
	}
	if !l.TryStart("a") {
		t.Fatal("the chat could not take the reserved release")
	}
	l.End("a") // a chat's release is open to Acquire
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("Acquire gave up")
		}
	case <-time.After(time.Second):
		t.Fatal("Acquire did not get the agent after the chat ended")
	}
	l.End("a") // an Acquire holder again: reserved for the chat

	// The mailbox found nothing it could start: it gives the release back.
	go func() { got <- l.Acquire(ctx, "a") }()
	time.Sleep(20 * time.Millisecond)
	l.Unreserve("a")
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("Acquire gave up")
		}
	case <-time.After(time.Second):
		t.Fatal("Acquire still waited after the mailbox gave the release back")
	}
	l.End("a")
}

// Without waiting chats a release goes straight to the next Acquire.
func TestAgentRunLock_NoWaitingChatNoReservation(t *testing.T) {
	l := NewAgentRunLock()
	l.SetMailboxWaiting(func(string) bool { return false })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !l.Acquire(ctx, "a") {
		t.Fatal("Acquire")
	}
	l.End("a")
	if !l.Acquire(ctx, "a") {
		t.Fatal("a release with no waiting chat was reserved")
	}
	l.End("a")
}
