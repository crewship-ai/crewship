package chatqueue

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

func mustAlreadyAccepted(t *testing.T, err error) Acceptance {
	t.Helper()
	var accepted *AlreadyAcceptedError
	if !errors.As(err, &accepted) {
		t.Fatalf("err = %v, want *AlreadyAcceptedError", err)
	}
	return accepted.Acceptance
}

// A queued send's acceptance outlives its queue row: a resend before the
// claim and while the item is starting answers the item; once the item is
// saved as a transcript message it answers that message; once its author
// removed it, it answers the removed item. Nothing is queued again.
func TestAcceptance_QueuedSendSurvivesClaimSaveAndRemove(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	req := NewItem{ChatID: "chat", UserID: "alice", Content: "once", ClientMessageID: "cm-q"}
	first, existed, err := s.EnqueueItem(ctx, req)
	if err != nil || existed {
		t.Fatalf("first: %+v %v %v", first, existed, err)
	}
	// Before the claim.
	if again, existed, err := s.EnqueueItem(ctx, req); err != nil || !existed || again.ID != first.ID {
		t.Fatalf("resend before claim: %+v %v %v", again, existed, err)
	}
	// After the claim (starting, not saved yet).
	if claimed, ok, err := s.ClaimNext(ctx, "chat"); err != nil || !ok || claimed.ID != first.ID {
		t.Fatalf("claim: %+v %v %v", claimed, ok, err)
	}
	if again, existed, err := s.EnqueueItem(ctx, req); err != nil || !existed || again.ID != first.ID || again.State != StateStarting {
		t.Fatalf("resend after claim: %+v %v %v", again, existed, err)
	}
	// Saved: the queue row is gone, the acceptance names the message.
	if err := s.DeleteSaved(ctx, "chat", first.ID, "msg-1"); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.EnqueueItem(ctx, req)
	if a := mustAlreadyAccepted(t, err); a.QueuedItemID != first.ID || a.MessageID != "msg-1" || a.State != AcceptanceAccepted {
		t.Fatalf("resend after save: %+v", a)
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 0 {
		t.Fatalf("queue after the resends: %+v, want empty", items)
	}

	// Removed by its author before it ran.
	removed, _, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "gone", ClientMessageID: "cm-r"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(ctx, "chat", removed.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "gone", ClientMessageID: "cm-r"})
	if a := mustAlreadyAccepted(t, err); a.QueuedItemID != removed.ID || a.MessageID != "" {
		t.Fatalf("resend after remove: %+v", a)
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 0 {
		t.Fatalf("the removed message was queued again: %+v", items)
	}
}

// The reservation lifecycle of a send that runs at once.
func TestAcceptance_ReserveAcceptRelease(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	token, _, err := s.ReserveSend(ctx, "chat", "alice", "cm-d")
	if err != nil || token == "" {
		t.Fatalf("reserve: %q %v", token, err)
	}
	if again, existing, err := s.ReserveSend(ctx, "chat", "alice", "cm-d"); err != nil || again != "" || existing.State != AcceptancePending || existing.Reservation != token {
		t.Fatalf("second reserve while pending: %q %+v %v", again, existing, err)
	}
	// Refused before anything was saved: the id is free again.
	if err := s.ReleaseSend(ctx, token); err != nil {
		t.Fatal(err)
	}
	token, _, err = s.ReserveSend(ctx, "chat", "alice", "cm-d")
	if err != nil || token == "" {
		t.Fatalf("reserve after release: %q %v", token, err)
	}
	if err := s.AcceptReservedSend(ctx, token, "msg-d"); err != nil {
		t.Fatal(err)
	}
	// An accepted record stays through its own release.
	if err := s.ReleaseSend(ctx, token); err != nil {
		t.Fatal(err)
	}
	if again, existing, err := s.ReserveSend(ctx, "chat", "alice", "cm-d"); err != nil || again != "" || existing.State != AcceptanceAccepted || existing.MessageID != "msg-d" {
		t.Fatalf("reserve after accept: %q %+v %v", again, existing, err)
	}
	// A queued resend of the same id is answered from the record.
	_, _, err = s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "x", ClientMessageID: "cm-d"})
	if a := mustAlreadyAccepted(t, err); a.MessageID != "msg-d" {
		t.Fatalf("queued resend of an accepted direct send: %+v", a)
	}
	if err := s.AcceptReservedSend(ctx, token, "msg-other"); !errors.Is(err, ErrReservationLost) {
		t.Fatalf("second accept: %v, want ErrReservationLost", err)
	}

	// A save that failed after the acceptance gives the id back.
	t2, _, _ := s.ReserveSend(ctx, "chat", "alice", "cm-u")
	if err := s.AcceptReservedSend(ctx, t2, "msg-u"); err != nil {
		t.Fatal(err)
	}
	if err := s.UnacceptReservedSend(ctx, t2); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseSend(ctx, t2); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.AcceptedSend(ctx, "chat", "alice", "cm-u"); err != nil || found {
		t.Fatalf("undone acceptance still recorded: %v %v", found, err)
	}
}

// A reserved send that is queued turns its reservation into the acceptance
// in the queue insert; a reservation that is no longer pending queues
// nothing.
func TestAcceptance_EnqueueWithReservation(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	token, _, err := s.ReserveSend(ctx, "chat", "alice", "cm-e")
	if err != nil {
		t.Fatal(err)
	}
	it, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "q", ClientMessageID: "cm-e", Reservation: token})
	if err != nil || existed {
		t.Fatalf("enqueue with reservation: %+v %v %v", it, existed, err)
	}
	a, found, err := s.AcceptedSend(ctx, "chat", "alice", "cm-e")
	if err != nil || !found || a.State != AcceptanceAccepted || a.QueuedItemID != it.ID {
		t.Fatalf("acceptance: %+v %v %v", a, found, err)
	}

	stale, _, _ := s.ReserveSend(ctx, "chat", "alice", "cm-s")
	if err := s.ReleaseSend(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "q2", ClientMessageID: "cm-s", Reservation: stale}); !errors.Is(err, ErrReservationLost) {
		t.Fatalf("enqueue on a released reservation: %v, want ErrReservationLost", err)
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 1 {
		t.Fatalf("queue: %+v, want only the first item", items)
	}
}

// Many concurrent copies of one send: exactly one reservation, every other
// copy sees it.
func TestAcceptance_ConcurrentReserveExactlyOne(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	const n = 16
	var wg sync.WaitGroup
	var won atomic.Int32
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			token, existing, err := s.ReserveSend(ctx, "chat", "alice", "cm-race")
			if err != nil {
				t.Errorf("reserve: %v", err)
				return
			}
			if token != "" {
				won.Add(1)
			} else if existing.ClientMessageID != "cm-race" {
				t.Errorf("loser saw %+v", existing)
			}
		}()
	}
	close(start)
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d copies reserved the id, want 1", won.Load())
	}
}

// Concurrent queued copies of a send that does not hold a reservation (the
// store's own path): one item, every other copy gets it back.
func TestAcceptance_ConcurrentEnqueueExactlyOne(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	const n = 12
	var wg sync.WaitGroup
	var created atomic.Int32
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "race", ClientMessageID: "cm-qr"})
			if err != nil {
				t.Errorf("enqueue: %v", err)
				return
			}
			if !existed {
				created.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if created.Load() != 1 {
		t.Fatalf("%d copies queued, want 1", created.Load())
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 1 {
		t.Fatalf("queue: %+v", items)
	}
}

// The same id from another sender, or in another chat, is another send.
func TestAcceptance_DifferentSenderOrChatIsNotDeduped(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	for _, k := range []struct{ chat, user string }{{"chat", "alice"}, {"chat", "bob"}, {"other", "alice"}} {
		token, existing, err := s.ReserveSend(ctx, k.chat, k.user, "same-id")
		if err != nil || token == "" {
			t.Fatalf("%s/%s: %q %+v %v, want its own reservation", k.chat, k.user, token, existing, err)
		}
		if err := s.AcceptReservedSend(ctx, token, "msg-"+k.chat+"-"+k.user); err != nil {
			t.Fatal(err)
		}
	}
	a, found, err := s.AcceptedSend(ctx, "chat", "bob", "same-id")
	if err != nil || !found || a.MessageID != "msg-chat-bob" {
		t.Fatalf("bob's record: %+v %v %v", a, found, err)
	}
	// Queued sends too.
	if _, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "other", UserID: "bob", Content: "q", ClientMessageID: "same-id"}); err != nil || existed {
		t.Fatalf("bob in the other chat: %v %v", existed, err)
	}
}

// After a restart (the database reopened, a new store) an accepted send is
// still answered, and the boot releases only reservations that never
// became an acceptance.
func TestAcceptance_SurvivesReopenAndBootReleasesPending(t *testing.T) {
	d := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('alice','alice@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew','ws','Crew','crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent','ws','crew','Agent','agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('chat','ws','agent','alice','CHAT','UI')`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	ctx := context.Background()
	before := NewStore(d.DB)
	direct, _, _ := before.ReserveSend(ctx, "chat", "alice", "cm-direct")
	if err := before.AcceptReservedSend(ctx, direct, "msg-direct"); err != nil {
		t.Fatal(err)
	}
	queued, _, err := before.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "q", ClientMessageID: "cm-queued"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := before.ReserveSend(ctx, "chat", "alice", "cm-interrupted"); err != nil {
		t.Fatal(err)
	}

	reopened, err := database.Open("file:" + d.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after := NewStore(reopened.DB)
	if err := after.ReleasePendingSends(ctx); err != nil {
		t.Fatal(err)
	}
	if a, found, err := after.AcceptedSend(ctx, "chat", "alice", "cm-direct"); err != nil || !found || a.MessageID != "msg-direct" {
		t.Fatalf("direct send after restart: %+v %v %v", a, found, err)
	}
	if again, existed, err := after.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "q", ClientMessageID: "cm-queued"}); err != nil || !existed || again.ID != queued.ID {
		t.Fatalf("queued send after restart: %+v %v %v", again, existed, err)
	}
	if token, _, err := after.ReserveSend(ctx, "chat", "alice", "cm-interrupted"); err != nil || token == "" {
		t.Fatalf("an interrupted admission keeps its id after the restart: %q %v", token, err)
	}
}

// Retention: records older than the cutoff go, except one whose queue item
// still waits.
func TestAcceptance_Expire(t *testing.T) {
	db := queueTestDB(t)
	s := NewStore(db)
	ctx := context.Background()
	old := time.Now().UTC().Add(-8 * 24 * time.Hour)
	s.now = func() time.Time { return old }
	token, _, _ := s.ReserveSend(ctx, "chat", "alice", "cm-old")
	if err := s.AcceptReservedSend(ctx, token, "msg-old"); err != nil {
		t.Fatal(err)
	}
	waiting, _, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "still queued", ClientMessageID: "cm-waiting"})
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Now().UTC() }
	fresh, _, _ := s.ReserveSend(ctx, "chat", "alice", "cm-fresh")
	if err := s.AcceptReservedSend(ctx, fresh, "msg-fresh"); err != nil {
		t.Fatal(err)
	}
	n, err := ExpireAcceptedSends(ctx, db, time.Now().Add(-AcceptanceRetention))
	if err != nil || n != 1 {
		t.Fatalf("expired %d %v, want 1", n, err)
	}
	if _, found, _ := s.AcceptedSend(ctx, "chat", "alice", "cm-old"); found {
		t.Fatal("the old record survived retention")
	}
	if a, found, _ := s.AcceptedSend(ctx, "chat", "alice", "cm-waiting"); !found || a.QueuedItemID != waiting.ID {
		t.Fatal("the record of a still queued item expired")
	}
	if _, found, _ := s.AcceptedSend(ctx, "chat", "alice", "cm-fresh"); !found {
		t.Fatal("a fresh record expired")
	}
}
