package chatbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Safe retry (handoff §5.2): a send that repeats an accepted
// client_message_id gets the original outcome and starts nothing — before
// the queued item is claimed, after it is claimed, while it runs, after it
// completed and after a restart — and two concurrent copies of one send
// run once.

// dedupeFixture is the database and transcript a bridge (and, for the
// restart test, a second bridge) runs on.
type dedupeFixture struct {
	t    *testing.T
	db   *database.DB
	conv *conversation.Store
	dir  string
}

func newDedupeFixture(t *testing.T) *dedupeFixture {
	t.Helper()
	d := testutil.MigratedDB(t)
	seedDedupeDB(t, d)
	dir := t.TempDir()
	return &dedupeFixture{t: t, db: d, conv: conversation.NewStore(dir, slog.Default()), dir: dir}
}

func seedDedupeDB(t *testing.T, d *database.DB) {
	t.Helper()
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('user-1','u1@t.test'),('user-2','u2@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew-1','ws','Crew','test-crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-1','ws','crew-1','Agent','test-agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('chat-d1','ws','agent-1','user-1','CHAT','UI'),('chat-d2','ws','agent-1','user-1','CHAT','UI')`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
}

// bridge starts a bridge (a server process) on the fixture's data.
func (f *dedupeFixture) bridge(ctr provider.ContainerProvider) (*Bridge, *chatqueue.Store) {
	logger := slog.Default()
	resolver := &queueResolver{countingResolver: countingResolver{mockResolver: mockResolver{info: queueChatInfo()}}}
	b := New(orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger), ctr, f.conv, logcollector.NewWriter(f.dir, logger), resolver, BridgeConfig{}, logger)
	store := chatqueue.NewStore(f.db.DB)
	b.SetChatQueue(store, nil)
	return b, store
}

func withID(id string, queueIfBusy bool) ws.ChatMessageOption {
	return ws.ChatMessageOption{ClientMessageID: id, QueueIfBusy: queueIfBusy}
}

func userTurnIDs(conv *conversation.Store, chatID string) []string {
	msgs, _ := conv.Read(context.Background(), chatID, 0, 200)
	var ids []string
	for _, m := range msgs {
		if m.Role == conversation.RoleUser {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func newBlocking() *blockingContainer {
	return &blockingContainer{entered: make(chan struct{}), proceed: make(chan struct{}), err: fmt.Errorf("stop here")}
}

func (c *blockingContainer) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.callCount
}

// A send that ran at once and completed: the resend answers its saved
// message, whether it asks to be queued or not, and nothing runs again.
func TestSendDedupe_DirectSendAfterCompletion(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, store := f.bridge(ctr)
	ctx := context.Background()
	_ = b.HandleChatMessage(ctx, "user-1", "chat-d1", "do it once", func(ws.ChatEvent) {}, withID("cm-done", false))
	ids := userTurnIDs(f.conv, "chat-d1")
	if len(ids) != 1 || ctr.starts.Load() != 1 {
		t.Fatalf("first send: turns %v, starts %d", ids, ctr.starts.Load())
	}
	for _, queueIfBusy := range []bool{false, true} {
		dup := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "do it once", func(ws.ChatEvent) {}, withID("cm-done", queueIfBusy)), ws.AcceptedStatusSaved)
		if dup.MessageID != ids[0] || dup.QueuedItemID != "" {
			t.Fatalf("resend answered %+v, want message %s", dup, ids[0])
		}
	}
	if got := userTurnIDs(f.conv, "chat-d1"); len(got) != 1 || ctr.starts.Load() != 1 {
		t.Fatalf("after resends: turns %v, starts %d", got, ctr.starts.Load())
	}
	if items, _ := store.List(ctx, "chat-d1"); len(items) != 0 {
		t.Fatalf("a resend was queued: %+v", items)
	}
}

// A resend while the original's run is still live (its turn saved, the
// agent working): the duplicate answer, no second run and nothing queued.
func TestSendDedupe_ResendDuringRun(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := newBlocking()
	b, store := f.bridge(ctr)
	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		done <- b.HandleChatMessage(ctx, "user-1", "chat-d1", "long job", func(ws.ChatEvent) {}, withID("cm-live", true))
	}()
	select {
	case <-ctr.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the original never started")
	}
	ids := userTurnIDs(f.conv, "chat-d1")
	dup := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "long job", func(ws.ChatEvent) {}, withID("cm-live", true)), ws.AcceptedStatusSaved)
	if len(ids) != 1 || dup.MessageID != ids[0] {
		t.Fatalf("resend during run answered %+v, transcript %v", dup, ids)
	}
	queued, err := b.EnqueueIfBusy(ctx, "user-1", "chat-d1", "long job", withID("cm-live", true))
	if queued != nil {
		t.Fatalf("the busy-chat path queued the resend: %+v", queued)
	}
	if d := mustDuplicate(t, err, ws.AcceptedStatusSaved); d.MessageID != ids[0] {
		t.Fatalf("busy-chat resend answered %+v", d)
	}
	close(ctr.proceed)
	<-done
	if items, _ := store.List(ctx, "chat-d1"); len(items) != 0 {
		t.Fatalf("a resend was queued: %+v", items)
	}
	if got := ctr.calls(); got != 1 {
		t.Fatalf("%d runs started, want 1", got)
	}
}

// A queued send, resent after the mailbox claimed it and while it runs, and
// again after it completed: the duplicate names its item and, once saved,
// its message.
func TestSendDedupe_QueuedResendAfterClaimAndCompletion(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := newBlocking()
	b, store := f.bridge(ctr)
	ctx := context.Background()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	first := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "queued job", func(ws.ChatEvent) {}, withID("cm-q", true)))
	// Before the claim.
	if dup := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "queued job", func(ws.ChatEvent) {}, withID("cm-q", true)), ws.AcceptedStatusQueued); dup.QueuedItemID != first.ItemID {
		t.Fatalf("resend before claim: %+v", dup)
	}
	b.AgentRunLock().End("agent-1")
	b.WakeAgentMailbox("agent-1")
	select {
	case <-ctr.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued item never started")
	}
	// Claimed, saved and running.
	ids := userTurnIDs(f.conv, "chat-d1")
	dup := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "queued job", func(ws.ChatEvent) {}, withID("cm-q", true)), ws.AcceptedStatusSaved)
	if len(ids) != 1 || dup.QueuedItemID != first.ItemID || dup.MessageID != ids[0] {
		t.Fatalf("resend during the queued run: %+v, transcript %v", dup, ids)
	}
	close(ctr.proceed)
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
	// Completed.
	dup = mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "queued job", func(ws.ChatEvent) {}, withID("cm-q", true)), ws.AcceptedStatusSaved)
	if dup.MessageID != ids[0] {
		t.Fatalf("resend after completion: %+v", dup)
	}
	if items, _ := store.List(ctx, "chat-d1"); len(items) != 0 {
		t.Fatalf("queue after the resends: %+v", items)
	}
	if got := ctr.calls(); got != 1 {
		t.Fatalf("%d runs started, want 1", got)
	}
	if got := userTurnIDs(f.conv, "chat-d1"); len(got) != 1 {
		t.Fatalf("transcript %v, want one turn", got)
	}
}

// After a restart (a new bridge and store on the same data, the boot's queue
// recovery) the resend of a completed direct send and of a still queued send
// are answered as duplicates and start nothing.
func TestSendDedupe_ResendAfterRestart(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, _ := f.bridge(ctr)
	ctx := context.Background()
	_ = b.HandleChatMessage(ctx, "user-1", "chat-d1", "before restart", func(ws.ChatEvent) {}, withID("cm-r1", false))
	ids := userTurnIDs(f.conv, "chat-d1")
	b.AgentRunLock().TryStart("agent-1")
	queued := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-d2", "waits", func(ws.ChatEvent) {}, withID("cm-r2", true)))

	after, store := f.bridge(ctr)
	if err := after.RecoverQueueAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	after.AgentRunLock().TryStart("agent-1") // keep the queued item waiting
	defer after.AgentRunLock().End("agent-1")
	if dup := mustDuplicate(t, after.HandleChatMessage(ctx, "user-1", "chat-d1", "before restart", func(ws.ChatEvent) {}, withID("cm-r1", true)), ws.AcceptedStatusSaved); len(ids) != 1 || dup.MessageID != ids[0] {
		t.Fatalf("direct resend after restart: %+v, transcript %v", dup, ids)
	}
	if dup := mustDuplicate(t, after.HandleChatMessage(ctx, "user-1", "chat-d2", "waits", func(ws.ChatEvent) {}, withID("cm-r2", true)), ws.AcceptedStatusQueued); dup.QueuedItemID != queued.ItemID {
		t.Fatalf("queued resend after restart: %+v", dup)
	}
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs started, want 1", got)
	}
	if items, _ := store.List(ctx, "chat-d2"); len(items) != 1 {
		t.Fatalf("queue after restart: %+v, want the one item", items)
	}
}

// Concurrent copies of one send to a free agent: exactly one runs, every
// other copy waits for it to be accepted and gets the duplicate answer.
func TestSendDedupe_ConcurrentDirectCopiesRunOnce(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, _ := f.bridge(ctr)
	ctx := context.Background()
	const n = 8
	var wg sync.WaitGroup
	var duplicates atomic.Int32
	start := make(chan struct{})
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := b.HandleChatMessage(ctx, "user-1", "chat-d1", "exactly once", func(ws.ChatEvent) {}, withID("cm-race", false))
			var dup *ws.MessageAlreadyAccepted
			if errors.As(err, &dup) {
				duplicates.Add(1)
				return
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	if got := duplicates.Load(); got != n-1 {
		for err := range errs {
			t.Logf("non-duplicate answer: %v", err)
		}
		t.Fatalf("%d duplicate answers, want %d", got, n-1)
	}
	if got := userTurnIDs(f.conv, "chat-d1"); len(got) != 1 {
		t.Fatalf("transcript %v, want one turn", got)
	}
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs started, want 1", got)
	}
}

// Concurrent queued copies (the agent busy elsewhere): one item, the other
// copies answered as duplicates of it.
func TestSendDedupe_ConcurrentQueuedCopiesQueueOnce(t *testing.T) {
	f := newDedupeFixture(t)
	b, store := f.bridge(&countingFailContainer{})
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	const n = 8
	var wg sync.WaitGroup
	var queuedN, duplicates atomic.Int32
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := b.HandleChatMessage(ctx, "user-1", "chat-d1", "queue once", func(ws.ChatEvent) {}, withID("cm-qrace", true))
			var q *ws.MessageQueued
			var dup *ws.MessageAlreadyAccepted
			switch {
			case errors.As(err, &q):
				queuedN.Add(1)
			case errors.As(err, &dup) && dup.Status == ws.AcceptedStatusQueued:
				duplicates.Add(1)
			default:
				t.Errorf("unexpected answer %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if queuedN.Load() != 1 || duplicates.Load() != n-1 {
		t.Fatalf("%d queued, %d duplicates; want 1 and %d", queuedN.Load(), duplicates.Load(), n-1)
	}
	if items, _ := store.List(ctx, "chat-d1"); len(items) != 1 {
		t.Fatalf("queue: %+v, want one item", items)
	}
}

// The same id from another person in the same chat is another message.
func TestSendDedupe_DifferentUserSameIDIsNotDeduped(t *testing.T) {
	f := newDedupeFixture(t)
	b, store := f.bridge(&countingFailContainer{})
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	one := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "mine", func(ws.ChatEvent) {}, withID("shared-id", true)))
	two := mustQueue(t, b.HandleChatMessage(ctx, "user-2", "chat-d1", "theirs", func(ws.ChatEvent) {}, withID("shared-id", true)))
	if one.ItemID == two.ItemID {
		t.Fatal("two people's sends with one id became one item")
	}
	if items, _ := store.List(ctx, "chat-d1"); len(items) != 2 {
		t.Fatalf("queue: %+v, want both", items)
	}
}

// A send refused before anything was saved gives its id back: the retry is
// a send of its own.
func TestSendDedupe_RefusalBeforeSaveFreesTheID(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, store := f.bridge(ctr)
	ctx := context.Background()
	err := b.HandleChatMessage(ctx, "user-1", "chat-d1", "retry me", func(ws.ChatEvent) {}, ws.ChatMessageOption{ClientMessageID: "cm-free", Metadata: map[string]any{"page_context": map[string]any{"slug": 7}}})
	if err == nil {
		t.Fatal("a malformed Page context was accepted")
	}
	if _, found, _ := store.AcceptedSend(ctx, "chat-d1", "user-1", "cm-free"); found {
		t.Fatal("a refused send kept its client message id")
	}
	_ = b.HandleChatMessage(ctx, "user-1", "chat-d1", "retry me", func(ws.ChatEvent) {}, withID("cm-free", false))
	if got := userTurnIDs(f.conv, "chat-d1"); len(got) != 1 {
		t.Fatalf("the retry did not run as its own send: transcript %v", got)
	}
}

func TestSendDedupe_RestartDuringDirectAppend(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix signal exit status")
	}
	for _, saved := range []bool{false, true} {
		t.Run(fmt.Sprintf("transcript_saved_%t", saved), func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "chat.sqlite")
			db := testutil.MigratedDBAt(t, dbPath)
			seedDedupeDB(t, db)

			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSendDedupe_DirectAppendCrashChild$")
			cmd.Env = append(os.Environ(), "CREWSHIP_TEST_DIRECT_APPEND_CRASH_DIR="+dir,
				fmt.Sprintf("CREWSHIP_TEST_DIRECT_APPEND_CRASH_SAVED=%t", saved))
			output, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != -1 ||
				!bytes.Contains(output, []byte("reached direct append crash boundary")) {
				t.Fatalf("child did not die at the write boundary: %v\n%s", err, output)
			}
			reopened, err := database.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			fixture := &dedupeFixture{t: t, db: reopened, conv: conversation.NewStore(dir, slog.Default()), dir: dir}
			container := &countingFailContainer{}
			restarted, _ := fixture.bridge(container)
			if err := restarted.RecoverQueueAfterRestart(ctx); err != nil {
				t.Fatal(err)
			}
			send := func() error {
				return restarted.HandleChatMessage(ctx, "user-1", "chat-d1", "message", func(ws.ChatEvent) {}, withID("before-crash", false))
			}
			if !saved {
				_ = send() // The fake container fails after the user turn is saved.
			}
			duplicate := mustDuplicate(t, send(), ws.AcceptedStatusSaved)
			ids := userTurnIDs(fixture.conv, "chat-d1")
			if len(ids) != 1 || duplicate.MessageID != ids[0] {
				t.Fatalf("transcript turns %v, duplicate %+v", ids, duplicate)
			}
			if saved {
				messages, err := fixture.conv.ReadTranscript(ctx, "chat-d1")
				if err != nil || len(messages) != 2 || messages[1].ID != "notrun-"+ids[0] {
					t.Fatalf("interrupted turn is not visible: %+v, %v", messages, err)
				}
			}
			wantStarts := int32(1)
			if saved {
				wantStarts = 0
			}
			if got := container.starts.Load(); got != wantStarts {
				t.Fatalf("started %d runtimes, want %d", got, wantStarts)
			}
		})
	}
}

// TestSendDedupe_DirectAppendCrashChild stages the two real on-disk crash
// boundaries without running shutdown hooks or closing the database.
func TestSendDedupe_DirectAppendCrashChild(t *testing.T) {
	dir := os.Getenv("CREWSHIP_TEST_DIRECT_APPEND_CRASH_DIR")
	if dir == "" {
		t.Skip("crash fixture subprocess only")
	}
	db, err := database.Open(filepath.Join(dir, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store := chatqueue.NewStore(db.DB)
	reservation, _, err := store.ReserveSend(ctx, "chat-d1", "user-1", "before-crash")
	if err != nil || reservation == "" {
		t.Fatalf("reserve: %q, %v", reservation, err)
	}
	const messageID = "message-before-crash"
	if err := store.PrepareDirectSend(ctx, reservation, messageID); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("CREWSHIP_TEST_DIRECT_APPEND_CRASH_SAVED") == "true" {
		conv := conversation.NewStore(dir, slog.Default())
		if err := conv.Append(ctx, "chat-d1", conversation.Message{
			ID: messageID, Role: conversation.RoleUser, Content: "message", AuthorUserID: "user-1",
		}); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("reached direct append crash boundary")
	if err := self.Kill(); err != nil {
		t.Fatal(err)
	}
}
