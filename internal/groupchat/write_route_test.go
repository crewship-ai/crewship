package groupchat

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

// RouteWrites moves admitted writers onto the dedicated handle, and its removal
// returns them to the pool. A TEMP trigger exists on one connection only, so it
// shows which connection a Send wrote on.
func TestRouteWritesUsesDedicatedConnectionUntilUnrouted(t *testing.T) {
	s, db, path := fixture(t)
	c := create(t, s, "group", "u1")
	writer, err := database.OpenBackgroundWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	if got := writer.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("background writer pool = %d connections, want 1", got)
	}
	if _, err := writer.Exec(`CREATE TEMP TRIGGER mark_routed BEFORE INSERT ON workspace_conversation_outbox BEGIN SELECT RAISE(ABORT,'routed write'); END`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	unroute := RouteWrites(db, writer.DB)
	_, _, err = s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: "routed", Content: "hello"})
	if err == nil || !strings.Contains(err.Error(), "routed write") {
		t.Fatalf("send did not run on the dedicated connection: %v", err)
	}

	unroute()
	unroute() // idempotent
	if _, _, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: "pooled", Content: "hello"}); err != nil {
		t.Fatalf("send after unroute: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_conversation_outbox`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("outbox rows = %d, %v; want only the pooled send", n, err)
	}
}

// Unrouting waits for the writer that holds admission, so the caller may close
// the dedicated handle as soon as it returns.
func TestUnrouteWaitsForAdmittedWriter(t *testing.T) {
	_, db, path := fixture(t)
	writer, err := database.OpenBackgroundWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	unroute := RouteWrites(db, writer.DB)
	inside, finish := make(chan struct{}), make(chan struct{})
	txDone := make(chan error, 1)
	go func() {
		txDone <- WithWriteTransaction(context.Background(), db, func(*sql.Conn) error {
			close(inside)
			<-finish
			return nil
		})
	}()
	<-inside
	unrouted := make(chan struct{})
	go func() { unroute(); close(unrouted) }()
	select {
	case <-unrouted:
		t.Fatal("unroute returned while a writer was still on the dedicated connection")
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if err := <-txDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-unrouted:
	case <-time.After(5 * time.Second):
		t.Fatal("unroute did not return after the writer finished")
	}
}

func TestOutboxWakeSignalsAfterCommittedMessage(t *testing.T) {
	s, db, _ := fixture(t)
	c := create(t, s, "group", "u1")
	wake, stop := OutboxWake(db)
	defer stop()
	ctx := context.Background()
	if _, _, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: "one", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("committed message did not wake the dispatcher")
	}
	// A retried send with the same client ID adds no outbox row and no wake.
	if _, dup, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: "one", Content: "hello"}); err != nil || !dup {
		t.Fatalf("duplicate send: dup=%v err=%v", dup, err)
	}
	// A rejected send commits nothing and wakes nobody.
	if _, _, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: "two", Content: ""}); err == nil {
		t.Fatal("empty message accepted")
	}
	select {
	case <-wake:
		t.Fatal("wake without a new outbox row")
	default:
	}
	// Bursts coalesce into one pending wake.
	for _, id := range []string{"a", "b", "c"} {
		if _, _, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: id, Content: "burst"}); err != nil {
			t.Fatal(err)
		}
	}
	<-wake
	select {
	case <-wake:
		t.Fatal("a burst left more than one wake pending")
	default:
	}
	stop()
	if _, _, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: "after-stop", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
		t.Fatal("stopped listener still woken")
	default:
	}
}

func TestAcknowledgeEventsInKeepsFirstDeliveryAndChunks(t *testing.T) {
	s, db, _ := fixture(t)
	c := create(t, s, "group", "u1")
	ctx := context.Background()
	for i := range 3 {
		if _, _, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: string(rune('a' + i)), Content: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	var events []Event
	err := WithWriteTransaction(ctx, db, func(conn *sql.Conn) error {
		var err error
		events, err = PendingEventsIn(ctx, conn, 10)
		return err
	})
	if err != nil || len(events) != 3 {
		t.Fatalf("pending = %d, %v", len(events), err)
	}
	for i := 1; i < len(events); i++ {
		if events[i-1].CreatedAt > events[i].CreatedAt {
			t.Fatalf("pending events out of order: %+v", events)
		}
	}
	if _, err := db.Exec(`UPDATE workspace_conversation_outbox SET delivered_at='2026-01-01T00:00:00.000Z' WHERE id=?`, events[0].ID); err != nil {
		t.Fatal(err)
	}
	ids := []string{events[0].ID, events[1].ID, events[2].ID}
	for range 300 { // over one chunk; unknown ids are ignored
		ids = append(ids, "missing")
	}
	if err := WithWriteTransaction(ctx, db, func(conn *sql.Conn) error { return AcknowledgeEventsIn(ctx, conn, ids) }); err != nil {
		t.Fatal(err)
	}
	var pending int
	var first string
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_conversation_outbox WHERE delivered_at IS NULL`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after ack = %d, %v", pending, err)
	}
	if err := db.QueryRow(`SELECT delivered_at FROM workspace_conversation_outbox WHERE id=?`, events[0].ID).Scan(&first); err != nil || first != "2026-01-01T00:00:00.000Z" {
		t.Fatalf("first delivery time overwritten: %q %v", first, err)
	}
	if err := WithWriteTransaction(ctx, db, func(conn *sql.Conn) error { return AcknowledgeEventsIn(ctx, conn, []string{""}) }); err == nil {
		t.Fatal("empty event ID accepted")
	}
}

// Messages committed in the same millisecond share created_at; the outbox must
// still return them in commit order, not in the order of their random ids.
func TestPendingEventsBreakCreatedAtTiesByCommitOrder(t *testing.T) {
	s, db, _ := fixture(t)
	c := create(t, s, "group", "u1")
	ctx := context.Background()
	var want []string
	for i := range 20 {
		m, _, err := s.Send(ctx, "w", "u0", c.ID, SendInput{ClientID: fmt.Sprintf("m%02d", i), Content: "x"})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, m.ID)
	}
	if _, err := db.Exec(`UPDATE workspace_conversation_outbox SET created_at='2026-12-17T00:00:00.000Z'`); err != nil {
		t.Fatal(err)
	}
	events, err := s.PendingEvents(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != len(want) {
		t.Fatalf("pending = %d, want %d", len(events), len(want))
	}
	for i, e := range events {
		if e.MessageID != want[i] {
			t.Fatalf("event %d is message %s, want %s (commit order)", i, e.MessageID, want[i])
		}
	}
}
