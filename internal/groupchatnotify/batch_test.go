package groupchatnotify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/groupchat"
)

func sendN(t *testing.T, s *groupchat.Store, c groupchat.Conversation, prefix string, n int) {
	t.Helper()
	for i := range n {
		send(t, s, c, fmt.Sprintf("%s-%d", prefix, i))
	}
}

func pendingOutbox(t *testing.T, db *sql.DB) int {
	t.Helper()
	return count(t, db, `SELECT COUNT(*) FROM workspace_conversation_outbox WHERE delivered_at IS NULL`)
}

func notifiedSequence(t *testing.T, db *sql.DB, user string) int {
	t.Helper()
	return count(t, db, `SELECT COALESCE(MAX(CAST(json_extract(payload_json,'$.last_sequence') AS INTEGER)),0) FROM inbox_items WHERE target_user_id=?`, user)
}

// One pass acknowledges the previous batch in the same transaction that
// projects the next one; a later flush acknowledges the last batch.
func TestPassAcknowledgesPreviousBatchWithNextProjection(t *testing.T) {
	db, store, c := fixture(t, "group")
	d := New(db, &fakeHub{}, nil)
	ctx := t.Context()
	sendN(t, store, c, "first", 5)
	more, err := d.pass(ctx)
	if err != nil || more {
		t.Fatalf("pass: more=%v err=%v", more, err)
	}
	if got := notifiedSequence(t, db, "two"); got != 5 {
		t.Fatalf("projected up to %d, want 5", got)
	}
	if got := pendingOutbox(t, db); got != 5 {
		t.Fatalf("pending = %d, want 5: acknowledgement waits for the next transaction", got)
	}
	sendN(t, store, c, "second", 3)
	if _, err := d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := pendingOutbox(t, db); got != 3 {
		t.Fatalf("pending = %d, want only the second batch", got)
	}
	if got := notifiedSequence(t, db, "two"); got != 8 {
		t.Fatalf("projected up to %d, want 8", got)
	}
	if err := d.flushAcks(ctx); err != nil {
		t.Fatal(err)
	}
	if got := pendingOutbox(t, db); got != 0 {
		t.Fatalf("pending after flush = %d", got)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM inbox_items`); n != 1 {
		t.Fatalf("batching changed the one-item-per-conversation aggregate: %d", n)
	}
}

// The event and recipient bounds cut a batch in outbox order and report more.
func TestPassBoundsKeepOrderAndReportBacklog(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		maxEvents, maxRecipient int
	}{
		{"events", 2, batchRecipients},
		// Each event here has two recipients (author and member), so the
		// budget of three closes the batch after the second event.
		{"recipients", batchEvents, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store, c := fixture(t, "group")
			d := New(db, nil, nil)
			d.maxEvents, d.maxRecipients = tc.maxEvents, tc.maxRecipient
			sendN(t, store, c, "m", 5)
			// Messages committed within one millisecond share created_at.
			// Make that tie certain so the batch cut is tested on it every run.
			if _, err := db.Exec(`UPDATE workspace_conversation_outbox SET created_at='2026-12-17T00:00:00.000Z'`); err != nil {
				t.Fatal(err)
			}
			more, err := d.pass(t.Context())
			if err != nil || !more {
				t.Fatalf("first pass: more=%v err=%v, want a reported backlog", more, err)
			}
			if got := notifiedSequence(t, db, "two"); got != 2 {
				t.Fatalf("first batch projected up to %d, want the two oldest", got)
			}
			if len(d.pendingAck) != 2 {
				t.Fatalf("pending acknowledgements = %d, want 2", len(d.pendingAck))
			}
			if err := d.Drain(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := notifiedSequence(t, db, "two"); got != 5 {
				t.Fatalf("drain projected up to %d, want 5", got)
			}
			if got := pendingOutbox(t, db); got != 0 {
				t.Fatalf("pending after drain = %d", got)
			}
		})
	}
}

// A user gets one invalidation pair per conversation per batch, however many
// messages the batch holds; other conversations still get their own.
func TestBatchCoalescesInvalidationsPerUserAndConversation(t *testing.T) {
	db, store, c := fixture(t, "group")
	other, err := store.Create(context.Background(), "w", "one", groupchat.CreateInput{Title: "Other", Kind: "group", MemberIDs: []string{"two"}})
	if err != nil {
		t.Fatal(err)
	}
	sendN(t, store, c, "a", 4)
	sendN(t, store, other, "b", 2)
	hub := &fakeHub{}
	before := Metrics()
	if err := New(db, hub, nil).Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, call := range hub.calls {
		calls[call.user+"/"+call.event+"/"+call.payload.(map[string]string)["conversation_id"]]++
	}
	for _, user := range []string{"one", "two"} {
		for _, conv := range []string{c.ID, other.ID} {
			for _, event := range []string{"conversation.updated", "inbox.updated"} {
				if n := calls[user+"/"+event+"/"+conv]; n != 1 {
					t.Errorf("%s %s %s sent %d times, want 1", user, event, conv, n)
				}
			}
		}
	}
	if len(hub.calls) != 8 {
		t.Errorf("hub calls = %d, want 8", len(hub.calls))
	}
	after := Metrics()
	// 6 events x 2 recipients = 12 pairs, 4 sent.
	if got := after.BroadcastsCoalesced - before.BroadcastsCoalesced; got != 8 {
		t.Errorf("coalesced = %d, want 8", got)
	}
	if got := after.Events - before.Events; got != 6 {
		t.Errorf("events counted = %d, want 6", got)
	}
}

type failAfterHub struct {
	fakeHub
	left int
}

func (h *failAfterHub) BroadcastChannelContext(ctx context.Context, prefix, user, event string, payload any) error {
	if h.left == 0 {
		return errors.New("hub stopped")
	}
	h.left--
	return h.fakeHub.BroadcastChannelContext(ctx, prefix, user, event, payload)
}

// A hub failure part-way through a batch acknowledges none of it, and the
// replay converges on the same inbox state.
func TestBroadcastFailureMidBatchAcknowledgesNothing(t *testing.T) {
	db, store, c := fixture(t, "group")
	other, err := store.Create(context.Background(), "w", "one", groupchat.CreateInput{Title: "Other", Kind: "group", MemberIDs: []string{"two"}})
	if err != nil {
		t.Fatal(err)
	}
	sendN(t, store, c, "a", 2)
	sendN(t, store, other, "b", 2)
	d := New(db, &failAfterHub{left: 3}, nil)
	if err := d.Drain(t.Context()); err == nil {
		t.Fatal("hub failure went unreported")
	}
	if got := pendingOutbox(t, db); got != 4 {
		t.Fatalf("pending = %d, want the whole batch", got)
	}
	if len(d.pendingAck) != 0 {
		t.Fatalf("partly broadcast batch queued for acknowledgement: %v", d.pendingAck)
	}
	d.hub = &fakeHub{}
	if err := d.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := pendingOutbox(t, db); got != 0 {
		t.Fatalf("pending after retry = %d", got)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM inbox_items WHERE target_user_id='two' AND state='unread'`); n != 2 {
		t.Fatalf("retry produced %d unread items, want one per conversation", n)
	}
}

// A failed transaction keeps the previous batch queued for acknowledgement.
func TestFailedProjectionKeepsPreviousAcknowledgementQueued(t *testing.T) {
	db, store, c := fixture(t, "group")
	db.SetMaxOpenConns(1) // the TEMP trigger lives on this connection only
	d := New(db, nil, nil)
	ctx := t.Context()
	send(t, store, c, "first")
	if _, err := d.pass(ctx); err != nil {
		t.Fatal(err)
	}
	send(t, store, c, "second")
	if _, err := db.Exec(`CREATE TEMP TRIGGER fail_projection BEFORE UPDATE ON inbox_items BEGIN SELECT RAISE(ABORT,'storage unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pass(ctx); err == nil {
		t.Fatal("failed projection reported success")
	}
	if got := pendingOutbox(t, db); got != 2 {
		t.Fatalf("pending = %d: the rolled-back acknowledgement was lost or applied", got)
	}
	if len(d.pendingAck) != 1 {
		t.Fatalf("queued acknowledgements = %d, want the first event still queued", len(d.pendingAck))
	}
	if _, err := db.Exec(`DROP TRIGGER fail_projection`); err != nil {
		t.Fatal(err)
	}
	if err := d.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if got := pendingOutbox(t, db); got != 0 {
		t.Fatalf("pending after recovery = %d", got)
	}
	if got := notifiedSequence(t, db, "two"); got != 2 {
		t.Fatalf("projected up to %d, want 2", got)
	}
}

// The inbox row is visible before the hub has accepted the invalidations.
// Stop Run at the delivery boundary, before it can start a second pass.
type shutdownHub struct {
	fakeHub
	stopAfter int
	cancel    context.CancelFunc
}

func (h *shutdownHub) BroadcastChannelContext(ctx context.Context, prefix, user, event string, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.fakeHub.BroadcastChannelContext(ctx, prefix, user, event, payload); err != nil {
		return err
	}
	if len(h.calls) == h.stopAfter {
		h.cancel()
	}
	return nil
}

func TestRunFlushesAcknowledgementsOnShutdown(t *testing.T) {
	// Two recipients, each with a conversation and an inbox invalidation.
	const all = 4
	for _, tc := range []struct {
		name               string
		stopAfter, pending int
	}{
		{"delivered", all, 0},
		{"interrupted", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store, c := fixture(t, "group")
			send(t, store, c, "first")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hub := &shutdownHub{stopAfter: tc.stopAfter, cancel: cancel}
			d := New(db, hub, nil)
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("dispatcher did not stop")
			}
			if len(hub.calls) != tc.stopAfter || pendingOutbox(t, db) != tc.pending {
				t.Fatalf("delivered %d, pending %d", len(hub.calls), pendingOutbox(t, db))
			}
			if got := notifiedSequence(t, db, "two"); got != 1 {
				t.Fatalf("projected sequence before restart = %d", got)
			}

			// A new dispatcher sees only durable state. An interrupted broadcast
			// repeats invalidations, but must not reopen an already read item.
			if _, err := db.Exec("UPDATE inbox_items SET state='read' WHERE target_user_id='two'"); err != nil {
				t.Fatal(err)
			}
			restarted := &fakeHub{}
			if err := New(db, restarted, nil).Drain(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := len(restarted.calls); got != tc.pending*all || pendingOutbox(t, db) != 0 {
				t.Fatalf("after restart: delivered %d, pending %d", got, pendingOutbox(t, db))
			}
			if count(t, db, "SELECT COUNT(*) FROM inbox_items WHERE target_user_id='two'") != 1 ||
				count(t, db, "SELECT COUNT(*) FROM inbox_items WHERE target_user_id='two' AND state='read'") != 1 {
				t.Fatal("replay changed or duplicated the read notification")
			}
		})
	}
}
