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
	if !l.TryStartChat("a", true) {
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

// A release while chats wait is reserved for the mailbox against every
// TryStart: a direct chat send and a routine step's TryStart both lose it,
// only the mailbox's own pick takes it (F6).
func TestAgentRunLock_ReleaseWhileChatsWaitRefusesTryStart(t *testing.T) {
	for _, chatRelease := range []bool{false, true} {
		l := NewAgentRunLock()
		l.SetMailboxWaiting(func(string) bool { return true })
		if chatRelease {
			if !l.TryStartChat("a", false) {
				t.Fatal("first chat claim")
			}
		} else if !l.TryStart("a") {
			t.Fatal("first background claim")
		}
		l.End("a")
		if l.TryStartChat("a", false) {
			t.Fatalf("chatRelease=%v: a direct chat send took a release reserved for the mailbox", chatRelease)
		}
		if l.TryStart("a") {
			t.Fatalf("chatRelease=%v: a routine step's TryStart took a release reserved for the mailbox", chatRelease)
		}
		if !l.TryStartChat("a", true) {
			t.Fatalf("chatRelease=%v: the mailbox's pick could not take the reserved release", chatRelease)
		}
		l.End("a")
	}
}

// A chat's release stays open to Acquire (chat and background alternate),
// while a background holder's release holds Acquire back too.
func TestAgentRunLock_ChatReleaseStaysOpenToAcquire(t *testing.T) {
	l := NewAgentRunLock()
	l.SetMailboxWaiting(func(string) bool { return true })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !l.TryStartChat("a", false) {
		t.Fatal("chat claim")
	}
	l.End("a")
	if !l.Acquire(ctx, "a") {
		t.Fatal("Acquire after a chat's release")
	}
	l.End("a") // background holder: reserved for Acquire too
	short, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShort()
	if l.Acquire(short, "a") {
		t.Fatal("Acquire took a background holder's release reserved for the mailbox")
	}
	l.Unreserve("a")
	if !l.TryStartChat("a", false) {
		t.Fatal("a direct send could not take a release the mailbox gave back")
	}
	l.End("a")
}

// lockWaiting reports how many Acquire callers wait on key.
func lockWaiting(l *AgentRunLock, key string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.waiting[key]
}

// A chat's release while an Acquire caller waits and chats still wait in the
// mailbox goes to the Acquire caller: neither the mailbox's pick nor any
// TryStart can take it first, so a waiting assignment is not starved by a
// mailbox that keeps the agent busy one chat after another.
func TestAgentRunLock_ChatReleaseGoesToWaitingAcquire(t *testing.T) {
	l := NewAgentRunLock()
	l.SetMailboxWaiting(func(string) bool { return true })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !l.TryStartChat("a", false) {
		t.Fatal("chat claim")
	}
	// An Acquire caller blocked on the key, frozen before it wakes: the
	// hand-off must not depend on how fast it is scheduled.
	l.mu.Lock()
	l.waiting["a"]++
	l.mu.Unlock()
	l.End("a")
	if l.FreeForMailbox("a") {
		t.Fatal("the mailbox sees the agent free while an Acquire caller waits for a chat's release")
	}
	if l.TryStartChat("a", true) {
		t.Fatal("the mailbox's pick took a chat's release that a waiting Acquire caller was owed")
	}
	if l.TryStartChat("a", false) || l.TryStart("a") {
		t.Fatal("a TryStart took a chat's release that a waiting Acquire caller was owed")
	}
	l.Unreserve("a") // the mailbox's waker giving its release back must not end the caller's
	if l.TryStartChat("a", true) {
		t.Fatal("Unreserve ended a release reserved for the Acquire caller")
	}
	l.mu.Lock()
	l.waiting["a"]-- // the caller wakes
	l.mu.Unlock()
	if !l.Acquire(ctx, "a") {
		t.Fatal("the waiting Acquire caller did not get the chat's release")
	}
	l.End("a") // background holder: the mailbox goes next
	if !l.TryStartChat("a", true) {
		t.Fatal("the mailbox's pick could not take the assignment's release")
	}
	l.End("a")
}

// An Acquire caller that gives up hands a release reserved for it back to
// the chat mailbox and wakes it.
func TestAgentRunLock_GivenUpAcquireReturnsReleaseToMailbox(t *testing.T) {
	l := NewAgentRunLock()
	l.SetMailboxWaiting(func(string) bool { return true })
	woken := make(chan struct{}, 4)
	l.SetOnRelease(func(string) { woken <- struct{}{} })
	if !l.TryStartChat("a", false) {
		t.Fatal("chat claim")
	}
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan bool, 1)
	go func() { got <- l.Acquire(ctx, "a") }()
	for lockWaiting(l, "a") == 0 {
		time.Sleep(time.Millisecond)
	}
	// Reserve the release for the waiter without letting it run: End
	// under the lock's view, then cancel before the waiter wakes.
	l.mu.Lock()
	delete(l.active, "a")
	l.reserved["a"] = lockReservation{until: time.Now().Add(mailboxHandoff), waiters: true}
	l.mu.Unlock()
	if l.TryStartChat("a", true) {
		t.Fatal("the mailbox's pick took a release reserved for the Acquire caller")
	}
	cancel()
	if <-got {
		t.Fatal("a cancelled Acquire claimed the key")
	}
	select {
	case <-woken:
	case <-time.After(time.Second):
		t.Fatal("the mailbox was not woken when the Acquire caller gave up")
	}
	if !l.TryStartChat("a", true) {
		t.Fatal("the mailbox's pick could not take the release the Acquire caller gave back")
	}
	l.End("a")
}
