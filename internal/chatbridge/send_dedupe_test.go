package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

func TestQueuedHumanSendWithoutQueueStore(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, store := f.bridge(ctr)
	ctx := t.Context()
	item, err := store.Enqueue(ctx, "chat-d1", "user-1", "queued request", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	b.SetChatQueue(nil, nil)
	err = b.HandleChatMessage(ctx, "user-1", "chat-d1", item.Content, func(ws.ChatEvent) {}, ws.ChatMessageOption{QueuedItemID: item.ID})
	if err == nil || len(userTurnIDs(f.conv, "chat-d1")) != 0 || ctr.starts.Load() != 0 {
		t.Fatalf("queued send without a store: err=%v, starts=%d", err, ctr.starts.Load())
	}
	if _, err := store.Get(ctx, "chat-d1", item.ID); err != nil {
		t.Fatalf("original request: %v", err)
	}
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

func TestSendDedupe_SaveBetweenReservationAndReply(t *testing.T) {
	ctx := t.Context()
	ctr := &countingFailContainer{}
	b, store := newDedupeFixture(t).bridge(ctr)
	n := chatqueue.NewItem{ChatID: "chat-d1", UserID: "user-1", ClientMessageID: "retry", Content: "once"}
	item, _, err := store.EnqueueItem(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	// Pause a duplicate after the store lookup, then let the original finish
	// before the bridge constructs its reply.
	token, existing, err := store.ReserveSend(ctx, n.ChatID, n.UserID, n.ClientMessageID)
	if err != nil || token != "" || existing.State != chatqueue.AcceptanceAccepted {
		t.Fatalf("duplicate reservation = %q, %+v, %v", token, existing, err)
	}
	if err := store.DeleteSaved(ctx, n.ChatID, item.ID, "saved-turn"); err != nil {
		t.Fatal(err)
	}
	reply := alreadyAccepted(existing)
	if reply.Status != ws.AcceptedStatusQueued || reply.Position != item.Position || reply.QueuedItemID != item.ID {
		t.Errorf("reply for the queued snapshot = %+v", reply)
	}
	token, reply, err = b.ReserveSend(ctx, n.UserID, n.ChatID, n.ClientMessageID)
	if err != nil || token != "" || reply == nil || reply.Status != ws.AcceptedStatusSaved || reply.MessageID != "saved-turn" || ctr.starts.Load() != 0 {
		t.Fatalf("retry after save = %q, %+v, %v, starts=%d", token, reply, err, ctr.starts.Load())
	}
}

func TestSendDedupe_OnlyAuthorRemovalAnswersRemoved(t *testing.T) {
	ctx := t.Context()
	b, store := newDedupeFixture(t).bridge(&countingFailContainer{})
	n := chatqueue.NewItem{ChatID: "chat-d1", UserID: "user-1", ClientMessageID: "remove", Content: "once"}
	item, _, err := store.EnqueueItem(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Remove(ctx, n.ChatID, item.ID, "user-2"); !errors.Is(err, chatqueue.ErrNotAuthor) {
		t.Fatalf("remove by another user = %v", err)
	}
	// Moving the first item to the front gives it position zero.
	item, err = store.Promote(ctx, n.ChatID, item.ID, n.UserID)
	if err != nil || item.Position != 0 {
		t.Fatalf("promote = %+v, %v", item, err)
	}
	check := func(status string) {
		t.Helper()
		token, reply, err := b.ReserveSend(ctx, n.UserID, n.ChatID, n.ClientMessageID)
		if err != nil || token != "" || reply == nil || reply.Status != status || reply.QueuedItemID != item.ID || reply.MessageID != "" || reply.Position != 0 {
			t.Fatalf("want %s, got %q, %+v, %v", status, token, reply, err)
		}
	}
	check(ws.AcceptedStatusQueued)
	if err := store.Remove(ctx, n.ChatID, item.ID, n.UserID); err != nil {
		t.Fatal(err)
	}
	check(ws.AcceptedStatusRemoved)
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
	finish := finishBeforeCleanup(t, func() {
		close(ctr.proceed)
		select {
		case err := <-done:
			if err == nil {
				t.Error("expected the simulated runtime failure")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("direct send did not finish")
		}
	})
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
	finish()
	if items, err := store.List(ctx, "chat-d1"); err != nil || len(items) != 0 {
		t.Fatalf("a resend was queued: %+v, %v", items, err)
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
	release := sync.OnceFunc(func() { b.AgentRunLock().End("agent-1") })
	finish := finishBeforeCleanup(t, func() {
		close(ctr.proceed)
		release()
		waitFor(t, "the queued send to finish", func() bool {
			return ctr.calls() > 0 && mailboxSettled(b, "chat-d1")
		})
	})
	first := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "queued job", func(ws.ChatEvent) {}, withID("cm-q", true)))
	// Before the claim.
	if dup := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "queued job", func(ws.ChatEvent) {}, withID("cm-q", true)), ws.AcceptedStatusQueued); dup.QueuedItemID != first.ItemID {
		t.Fatalf("resend before claim: %+v", dup)
	}
	release()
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
	finish()
	// Completed.
	dup = mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "queued job", func(ws.ChatEvent) {}, withID("cm-q", true)), ws.AcceptedStatusSaved)
	if dup.MessageID != ids[0] {
		t.Fatalf("resend after completion: %+v", dup)
	}
	if items, err := store.List(ctx, "chat-d1"); err != nil || len(items) != 0 {
		t.Fatalf("queue after the resends: %+v, %v", items, err)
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
	// The old process never releases its lock. Only the restarted bridge
	// may run the durable item.
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the original agent")
	}
	queued := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-d2", "waits", func(ws.ChatEvent) {}, withID("cm-r2", true)))

	after, store := f.bridge(ctr)
	if err := after.RecoverQueueAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	release := holdFailingMailbox(t, after, ctr, "chat-d2")
	if dup := mustDuplicate(t, after.HandleChatMessage(ctx, "user-1", "chat-d1", "before restart", func(ws.ChatEvent) {}, withID("cm-r1", true)), ws.AcceptedStatusSaved); len(ids) != 1 || dup.MessageID != ids[0] {
		t.Fatalf("direct resend after restart: %+v, transcript %v", dup, ids)
	}
	if dup := mustDuplicate(t, after.HandleChatMessage(ctx, "user-1", "chat-d2", "waits", func(ws.ChatEvent) {}, withID("cm-r2", true)), ws.AcceptedStatusQueued); dup.QueuedItemID != queued.ItemID {
		t.Fatalf("queued resend after restart: %+v", dup)
	}
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs started, want 1", got)
	}
	if items, err := store.List(ctx, "chat-d2"); err != nil || len(items) != 1 || items[0].ID != queued.ItemID {
		t.Fatalf("queue after restart: %+v, %v, want the one item", items, err)
	}
	release()
	assertMailboxSaved(t, store, "chat-d2", "cm-r2", queued.ItemID)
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
	ctr := &countingFailContainer{}
	b, store := f.bridge(ctr)
	ctx := context.Background()
	release := holdFailingMailbox(t, b, ctr, "chat-d1")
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
	items, err := store.List(ctx, "chat-d1")
	if err != nil || len(items) != 1 {
		t.Fatalf("queue: %+v, %v, want one item", items, err)
	}
	release()
	assertMailboxSaved(t, store, "chat-d1", "cm-qrace", items[0].ID)
}

func assertMailboxSaved(t *testing.T, store *chatqueue.Store, chat, clientID, itemID string) {
	t.Helper()
	items, err := store.List(t.Context(), chat)
	if err != nil || len(items) != 0 {
		t.Fatalf("queue after release: %+v, %v", items, err)
	}
	a, found, err := store.AcceptedSend(t.Context(), chat, "user-1", clientID)
	if err != nil || !found || a.QueuedItemID != itemID || a.MessageID != queuedMessageID(itemID) {
		t.Fatalf("saved receipt: %+v, found=%v, err=%v", a, found, err)
	}
}

// The same id from another person in the same chat is another message.
func TestSendDedupe_DifferentUserSameIDIsNotDeduped(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, store := f.bridge(ctr)
	ctx := context.Background()
	release := holdFailingMailbox(t, b, ctr, "chat-d1")
	one := mustQueue(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "mine", func(ws.ChatEvent) {}, withID("shared-id", true)))
	two := mustQueue(t, b.HandleChatMessage(ctx, "user-2", "chat-d1", "theirs", func(ws.ChatEvent) {}, withID("shared-id", true)))
	if one.ItemID == two.ItemID {
		t.Fatal("two people's sends with one id became one item")
	}
	if items, err := store.List(ctx, "chat-d1"); err != nil || len(items) != 2 {
		t.Fatalf("queue: %+v, %v, want both", items, err)
	}
	release()
	// The first run fails after saving its turn. The same client ID still
	// names a separate, paused item for the other sender.
	items, err := store.List(ctx, "chat-d1")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != two.ItemID || items[0].UserID != "user-2" || items[0].State != chatqueue.StatePaused {
		t.Fatalf("after release: %+v, want only the second sender's item paused", items)
	}
	saved := mustDuplicate(t, b.HandleChatMessage(ctx, "user-1", "chat-d1", "mine", func(ws.ChatEvent) {}, withID("shared-id", true)), ws.AcceptedStatusSaved)
	waiting := mustDuplicate(t, b.HandleChatMessage(ctx, "user-2", "chat-d1", "theirs", func(ws.ChatEvent) {}, withID("shared-id", true)), ws.AcceptedStatusQueued)
	if saved.QueuedItemID != one.ItemID || saved.MessageID != queuedMessageID(one.ItemID) || waiting.QueuedItemID != two.ItemID || waiting.MessageID != "" || ctr.starts.Load() != 1 {
		t.Fatalf("first=%+v second=%+v starts=%d", *saved, *waiting, ctr.starts.Load())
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

func TestDocumentChoiceRetryAfterBusyAndLostReply(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, store := f.bridge(ctr)
	ctx := context.Background()
	opt := ws.ChatMessageOption{ClientMessageID: "doc-retry", AcceptDocument: func() {}}
	send := func() error {
		return b.HandleChatMessage(ctx, "user-1", "chat-d1", "read", func(ws.ChatEvent) {}, opt)
	}
	if !b.tryMarkRunStart("chat-d1") {
		t.Fatal("busy setup")
	}
	if err := send(); !errors.Is(err, ws.ErrAgentBusy) {
		t.Fatalf("busy send: %v", err)
	}
	if _, found, err := store.AcceptedSend(ctx, "chat-d1", "user-1", opt.ClientMessageID); err != nil || found {
		t.Fatal("busy refusal must release the id")
	}
	b.markRunEnd("chat-d1")
	_ = send()
	dup := mustDuplicate(t, send(), ws.AcceptedStatusSaved)
	if ids := userTurnIDs(f.conv, "chat-d1"); len(ids) != 1 || ids[0] != dup.MessageID || ctr.starts.Load() != 1 {
		t.Fatalf("turns %v, starts %d", ids, ctr.starts.Load())
	}
}

func TestDeduplicatesSendsNeedsTheQueueStore(t *testing.T) {
	if (&Bridge{}).DeduplicatesSends() {
		t.Error("a bridge without a queue store promises to recognise repeats")
	}
	if !(&Bridge{queue: &chatqueue.Store{}}).DeduplicatesSends() {
		t.Error("a bridge with a queue store does not promise to recognise repeats")
	}
}
