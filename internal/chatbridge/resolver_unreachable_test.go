package chatbridge

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// gatedResolver fails every human resolve with err until err is cleared.
type gatedResolver struct {
	*queueResolver
	mu    sync.Mutex
	err   error
	fails int
}

func (r *gatedResolver) ResolveHumanChat(ctx context.Context, user, chat string) (*ChatInfo, error) {
	r.mu.Lock()
	err := r.err
	if err != nil {
		r.fails++
	}
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return r.queueResolver.ResolveHumanChat(ctx, user, chat)
}

func (r *gatedResolver) set(err error) {
	r.mu.Lock()
	r.err = err
	r.mu.Unlock()
}

func (r *gatedResolver) failures() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fails
}

// connectionRefused is what IPCResolver returns while the host's HTTP server
// is not listening yet: http.Client wraps the dial failure in *url.Error.
func connectionRefused() error {
	return fmt.Errorf("resolve agent: %w", &url.Error{Op: "Get", URL: "http://localhost:1/api/v1/internal/chats/chat-m1/resolve-human", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED),
	}})
}

func restartedMailboxBridge(t *testing.T) (*Bridge, *chatqueue.Store, *gatedResolver, func() int) {
	t.Helper()
	b, store, resolver, ctr, conv := queueBridge(t, queueChatInfo())
	b.AgentRunLock().TryStart("agent-1")
	queueWhileBusy(t, b, "chat-m1", "waited before restart")
	gated := &gatedResolver{queueResolver: resolver}
	b2 := New(b.orch, ctr, b.convStore, b.logWriter, gated, BridgeConfig{}, slog.Default())
	b2.SetChatQueue(store, nil)
	return b2, store, gated, func() int { return chatUserTurns(conv, "chat-m1", "waited before restart") }
}

func queuedItemState(store *chatqueue.Store, chatID string) (string, string) {
	items, _ := store.List(context.Background(), chatID)
	if len(items) != 1 {
		return "", ""
	}
	return items[0].State, items[0].NotRunReason
}

// After a restart the sweeper wakes waiting mailboxes before the host's HTTP
// server listens. A resolve that cannot reach the host is not an answer: the
// chat that only waited for its agent stays queued and starts once the host
// answers, instead of being paused.
func TestAgentMailbox_RestartResolverUnreachableKeepsChatQueued(t *testing.T) {
	prev := resolverRetryDelay
	resolverRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() { resolverRetryDelay = prev })
	b, store, resolver, turns := restartedMailboxBridge(t)
	resolver.set(connectionRefused())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.RecoverQueueAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	b.StartCredentialWaitSweeper(ctx)
	waitFor(t, "a refused resolve to settle the item", func() bool {
		state, _ := queuedItemState(store, "chat-m1")
		return resolver.failures() >= 1 && state != chatqueue.StateStarting
	})
	if state, reason := queuedItemState(store, "chat-m1"); state != chatqueue.StateQueued {
		t.Fatalf("after an unreachable resolver the item is %q (%q), want queued", state, reason)
	}
	resolver.set(nil)
	waitFor(t, "the waiting chat to run once the host answers", func() bool { return turns() == 1 })
}

// A host that answers and refuses the sender's authority still stops the
// item: only an unreachable host is temporary.
func TestAgentMailbox_RestartResolverRefusalStillPauses(t *testing.T) {
	b, store, resolver, turns := restartedMailboxBridge(t)
	resolver.set(&ResolveStatusError{Status: 403})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b.RecoverQueueAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	b.StartCredentialWaitSweeper(ctx)
	waitFor(t, "the refused item to pause", func() bool {
		state, _ := queuedItemState(store, "chat-m1")
		return state == chatqueue.StatePaused
	})
	if _, reason := queuedItemState(store, "chat-m1"); reason != chatqueue.NotRunAuthorityRevoked {
		t.Fatalf("not run reason %q, want %q", reason, chatqueue.NotRunAuthorityRevoked)
	}
	if n := turns(); n != 0 {
		t.Fatalf("refused item ran %d times", n)
	}
}
