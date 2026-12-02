package chatqueue

import (
	"context"
	"testing"
	"time"
)

// A wait the sweep left waiting moves behind the waits it has not looked at,
// so waits that never get a credential cannot fill every batch.
func TestStore_WaitingWaitsLeastRecentlyCheckedFirst(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	clock := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	for _, id := range []string{"m-old", "m-new"} {
		if err := s.AddWait(ctx, Wait{ChatID: "chat", MessageID: id, UserID: "alice", AgentID: "agent"}); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Minute)
	}
	first, err := s.WaitingWaits(ctx, 1)
	if err != nil || len(first) != 1 || first[0].MessageID != "m-old" {
		t.Fatalf("first batch %+v %v", first, err)
	}
	if err := s.MarkWaitChecked(ctx, "chat", "m-old"); err != nil {
		t.Fatal(err)
	}
	next, err := s.WaitingWaits(ctx, 1)
	if err != nil || len(next) != 1 || next[0].MessageID != "m-new" {
		t.Fatalf("a checked wait kept its place ahead of an unchecked one: %+v %v", next, err)
	}
	expired, err := s.ExpiredWaits(ctx, time.Date(2026, 12, 1, 8, 0, 30, 0, time.UTC), 10)
	if err != nil || len(expired) != 1 || expired[0].MessageID != "m-old" {
		t.Fatalf("expired %+v %v", expired, err)
	}
}

// A failed attempt leaves the follow-up pending with no queue item, never
// "queued" with none, and the next attempt waits for its backoff.
func TestStore_QueueAskFollowupFailureStaysPendingWithBackoff(t *testing.T) {
	db := queueTestDB(t)
	s := NewStore(db)
	ctx := context.Background()
	f := AskFollowup{EscalationID: "esc-1", ChatID: "chat", UserID: "alice", Content: "Who? — Jana"}
	if _, err := s.AddAskFollowup(ctx, f); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER fail_enqueue BEFORE INSERT ON chat_queued_messages BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := s.QueueAskFollowup(ctx, f); err == nil || claimed {
		t.Fatalf("queue with a failing insert: claimed=%v err=%v", claimed, err)
	}
	if state, _ := s.AskFollowupState(ctx, "esc-1"); state != AskFollowupPending {
		t.Fatalf("state after a failed attempt %q, want pending", state)
	}
	if err := s.DeferAskFollowup(ctx, "esc-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TRIGGER fail_enqueue`); err != nil {
		t.Fatal(err)
	}
	if due, _ := s.DueAskFollowups(ctx, time.Now(), 10); len(due) != 0 {
		t.Fatalf("retried before its backoff: %+v", due)
	}
	s.now = func() time.Time { return time.Now().Add(time.Minute) }
	due, _ := s.DueAskFollowups(ctx, time.Now(), 10)
	if len(due) != 1 {
		t.Fatalf("not retried after its backoff: %+v", due)
	}
	item, claimed, err := s.QueueAskFollowup(ctx, due[0])
	if err != nil || !claimed || item.ID == "" {
		t.Fatalf("retry: %+v %v %v", item, claimed, err)
	}
	if state, _ := s.AskFollowupState(ctx, "esc-1"); state != AskFollowupQueued {
		t.Fatalf("state %q, want queued", state)
	}
	if got := askFollowupBackoff(20); got != time.Hour {
		t.Fatalf("backoff cap %v", got)
	}
}

// The chat card's own send of the answer, queued while the asking run still
// streamed, is the delivery: the follow-up adds no second item.
func TestStore_QueueAskFollowupSkipsTextAlreadyQueued(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	f := AskFollowup{EscalationID: "esc-2", ChatID: "chat", UserID: "alice", Content: "Who? — Jana"}
	if _, err := s.AddAskFollowup(ctx, f); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(ctx, "chat", "alice", f.Content, nil, 0); err != nil {
		t.Fatal(err)
	}
	item, claimed, err := s.QueueAskFollowup(ctx, f)
	if err != nil || !claimed || item.ID != "" {
		t.Fatalf("got %+v %v %v", item, claimed, err)
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 1 {
		t.Fatalf("%d queued items, want the card's one", len(items))
	}
	if state, _ := s.AskFollowupState(ctx, "esc-2"); state != AskFollowupDelivered {
		t.Fatalf("state %q, want delivered", state)
	}
}
