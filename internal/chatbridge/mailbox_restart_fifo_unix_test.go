//go:build unix

package chatbridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Hold the first simulated agent invocation after its user turn has been saved.
// Count overlap from entry, including the time spent waiting at the gate.
type restartFIFOContainer struct {
	*recordingContainer
	entered, release chan struct{}
	started, inside  atomic.Int32
	overlap          atomic.Bool
}

func (c *restartFIFOContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if execHasHome(cfg.Env) && cfg.Stdin == nil {
		if c.inside.Add(1) > 1 {
			c.overlap.Store(true)
		}
		defer c.inside.Add(-1)
		if c.started.Add(1) == 1 {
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

// Stop the writer after admission, before it releases the busy agent. A fresh
// bridge must answer lost acknowledgements from disk, then drain each turn
// exactly once despite competing wakes. Use the fixture resolver and simulated runtime.
func TestAgentMailbox_RestartConcurrentRetriesKeepFIFO(t *testing.T) {
	const (
		childDir   = "CREWSHIP_TEST_MAILBOX_FIFO_DIR"
		exitQueued = 73
		agent      = "agent-1"
		chat       = "chat-d1"
	)
	want := []string{"first", "second", "third"}
	dir := os.Getenv(childDir)
	child := dir != ""
	if !child {
		dir = t.TempDir()
		seed := testutil.MigratedDBAt(t, filepath.Join(dir, "queue.sqlite"))
		seedDedupeDB(t, seed)
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), childDir+"="+dir)
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != exitQueued {
			t.Fatalf("writer did not exit after enqueue: %v\n%s", err, output)
		}
	}
	db, err := database.Open(filepath.Join(dir, "queue.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f := &dedupeFixture{t: t, db: db, dir: dir, conv: conversation.NewStore(dir, slog.Default())}
	ctr := &restartFIFOContainer{recordingContainer: successContainer(), entered: make(chan struct{}), release: make(chan struct{})}
	b, store := f.bridge(ctr)
	send := func(text string) error {
		return b.HandleChatMessage(t.Context(), "user-1", chat, text, func(ws.ChatEvent) {}, withID("restart-"+text, true))
	}
	receipts := filepath.Join(dir, "receipts.json")
	if child {
		if !b.AgentRunLock().TryStart(agent) {
			t.Fatal("could not hold agent")
		}
		var ids []string
		for _, text := range want {
			ids = append(ids, mustQueue(t, send(text)).ItemID)
		}
		data, err := json.Marshal(ids)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(receipts, data, 0600); err != nil {
			t.Fatal(err)
		}
		os.Exit(exitQueued)
	}
	data, err := os.ReadFile(receipts)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err = json.Unmarshal(data, &ids); err != nil {
		t.Fatal(err)
	}
	if err = b.RecoverQueueAfterRestart(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := store.List(t.Context(), chat)
	if err != nil || len(rows) != len(want) || len(ids) != len(want) {
		t.Fatalf("recovered rows %v, receipts %v, error %v", rows, ids, err)
	}
	for i, text := range want {
		if rows[i].Content != text || rows[i].ID != ids[i] {
			t.Fatalf("row %d: got %+v, want %q with ID %q", i, rows[i], text, ids[i])
		}
	}
	if !b.AgentRunLock().TryStart(agent) {
		t.Fatal("agent already running after recovery")
	}

	// The first wave precedes the drain. In the second wave only the first
	// turn has been saved. Its two followers must retain their queued IDs.
	retryWave := func(savedID string) {
		t.Helper()
		var wg sync.WaitGroup
		retry := make(chan struct{})
		replies := make([]error, 4*len(want))
		for i := range replies {
			wg.Go(func() {
				<-retry
				replies[i] = send(want[i%len(want)])
			})
		}
		close(retry)
		wg.Wait()
		for i, err := range replies {
			j := i % len(want)
			status, messageID := ws.AcceptedStatusQueued, ""
			if j == 0 && savedID != "" {
				status, messageID = ws.AcceptedStatusSaved, savedID
			}
			dup := mustDuplicate(t, err, status)
			if dup.QueuedItemID != ids[j] || dup.MessageID != messageID {
				t.Fatalf("retry %d: got %+v, want queue %s and message %q", i, dup, ids[j], messageID)
			}
		}
	}
	retryWave("")

	// End launches its callback asynchronously, once for our initial hold and
	// once per completed turn. Waiting for an idle lock misses pending callbacks.
	released := make(chan struct{}, 1+len(want))
	b.AgentRunLock().SetOnRelease(func(key string) {
		b.wakeAgentMailbox(key)
		released <- struct{}{}
	})
	finish := sync.OnceValue(func() int {
		close(ctr.release)
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		for i := range 1 + len(want) {
			select {
			case <-released:
			case <-timer.C:
				return i
			}
		}
		return 1 + len(want)
	})
	defer finish()
	b.AgentRunLock().End(agent)
	select {
	case <-ctr.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first recovered turn never entered Exec")
	}
	first := userTurnIDs(f.conv, chat)
	if len(first) != 1 || first[0] == "" {
		t.Fatalf("expected one saved turn during drain, got %v", first)
	}

	// All competing wakes must reach the mailbox while the original callback
	// is still executing the first turn. Join their synchronous bodies.
	var wg sync.WaitGroup
	wake := make(chan struct{})
	for range 12 {
		wg.Go(func() {
			<-wake
			b.wakeAgentMailbox(agent)
		})
	}
	close(wake)
	wg.Wait()
	retryWave(first[0])
	b.mailbox.mu.Lock()
	coalesced := b.mailbox.waking[agent] && b.mailbox.again[agent]
	b.mailbox.mu.Unlock()
	if !coalesced || ctr.inside.Load() != 1 || ctr.started.Load() != 1 {
		t.Fatalf("wakes during blocked Exec: coalesced=%v inside=%d started=%d", coalesced, ctr.inside.Load(), ctr.started.Load())
	}
	if n := finish(); n != 1+len(want) {
		t.Fatalf("only %d of %d release callbacks finished", n, 1+len(want))
	}
	waitFor(t, "mailbox to settle after release callbacks", func() bool { return mailboxSettled(b, chat) })
	assertEmpty := func(phase string) {
		t.Helper()
		if remaining, err := store.List(t.Context(), chat); err != nil || len(remaining) != 0 {
			t.Fatalf("queue %s: rows=%+v err=%v", phase, remaining, err)
		}
	}
	assertEmpty("before final retries")
	turns := userTurnIDs(f.conv, chat)
	if len(turns) != len(want) {
		t.Fatalf("user turn IDs %v, want %d", turns, len(want))
	}
	if turns[0] != first[0] {
		t.Fatalf("first turn ID changed from %s to %s", first[0], turns[0])
	}
	for i, text := range want {
		dup := mustDuplicate(t, send(text), ws.AcceptedStatusSaved)
		if dup.MessageID != turns[i] {
			t.Fatalf("saved retry %d: got %+v, want message %s", i, dup, turns[i])
		}
	}
	assertEmpty("after final retries")
	messages, err := f.conv.ReadTranscript(t.Context(), chat)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range messages {
		if m.Role == conversation.RoleUser {
			got = append(got, m.Content)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("saved order %v, want %v", got, want)
	}
	if ctr.overlap.Load() || ctr.runs.Load() != int32(len(want)) {
		t.Fatalf("overlap %v, runs %d", ctr.overlap.Load(), ctr.runs.Load())
	}
}
