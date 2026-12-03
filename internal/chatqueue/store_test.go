package chatqueue

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

func queueTestDB(t *testing.T) *sql.DB {
	t.Helper()
	d := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('alice','alice@t.test'),('bob','bob@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew','ws','Crew','crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent','ws','crew','Agent','agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('chat','ws','agent','alice','CHAT','UI'),('other','ws','agent','alice','CHAT','UI')`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	return d.DB
}

func TestStore_QueueLifecycle(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	a, err := s.Enqueue(ctx, "chat", "alice", "first", []Attachment{{Name: "a.png", Path: "attachments/chat/1/a.png"}}, 3)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Enqueue(ctx, "chat", "bob", "second", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if a.Position != 1 || b.Position != 2 || a.State != StateQueued || a.MaxTurns != 3 || len(a.Attachments) != 1 {
		t.Fatalf("enqueue: %+v %+v", a, b)
	}
	// Each item keeps its author; only the author removes or promotes it.
	if err := s.Remove(ctx, "chat", b.ID, "alice"); !errors.Is(err, ErrNotAuthor) {
		t.Fatalf("remove by another person: %v", err)
	}
	if _, err := s.Promote(ctx, "chat", a.ID, "bob"); !errors.Is(err, ErrNotAuthor) {
		t.Fatalf("promote by another person: %v", err)
	}
	// Another chat's id is not found here.
	if _, err := s.Get(ctx, "other", a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-chat get: %v", err)
	}
	// Claim takes the first queued item once.
	got, ok, err := s.ClaimNext(ctx, "chat")
	if err != nil || !ok || got.ID != a.ID || got.State != StateStarting || got.UserID != "alice" {
		t.Fatalf("claim: %+v %v %v", got, ok, err)
	}
	if err := s.Remove(ctx, "chat", a.ID, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a starting item must not be removable: %v", err)
	}
	if err := s.Delete(ctx, "chat", a.ID); err != nil {
		t.Fatal(err)
	}
	// Pause stops claims; Promote un-pauses one item and moves it first.
	if n, err := s.PauseChat(ctx, "chat"); err != nil || n != 1 {
		t.Fatalf("pause: %d %v", n, err)
	}
	if _, ok, _ := s.ClaimNext(ctx, "chat"); ok {
		t.Fatal("a paused queue was claimed")
	}
	c, _ := s.Enqueue(ctx, "chat", "alice", "third", nil, 0)
	p, err := s.Promote(ctx, "chat", b.ID, "bob")
	if err != nil || p.State != StateQueued || p.Position >= c.Position {
		t.Fatalf("promote: %+v %v", p, err)
	}
	items, _ := s.List(ctx, "chat")
	if len(items) != 2 || items[0].ID != b.ID || items[1].ID != c.ID {
		t.Fatalf("order after promote: %+v", items)
	}
	if err := s.Remove(ctx, "chat", c.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 1 {
		t.Fatalf("after remove: %+v", items)
	}
}

func TestStore_RestartPausesEverything(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	a, _ := s.Enqueue(ctx, "chat", "alice", "one", nil, 0)
	_, _ = s.Enqueue(ctx, "chat", "alice", "two", nil, 0)
	if _, ok, _ := s.ClaimNext(ctx, "chat"); !ok {
		t.Fatal("claim")
	}
	if err := s.AddWait(ctx, Wait{ChatID: "chat", MessageID: "m1", UserID: "alice", AgentID: "agent"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.ClaimWait(ctx, "chat", "m1"); !ok {
		t.Fatal("claim wait")
	}
	if err := s.PauseAllAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	items, _ := s.List(ctx, "chat")
	for _, it := range items {
		if it.State != StatePaused {
			t.Fatalf("item %s is %s after restart, want paused", it.ID, it.State)
		}
	}
	if items[0].ID != a.ID {
		t.Fatalf("restart reordered the queue: %+v", items)
	}
	if waits, _ := s.WaitingWaits(ctx, 10); len(waits) != 1 {
		t.Fatalf("a claimed wait must be waiting again after restart: %+v", waits)
	}
}

func TestStore_QueueCap(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	for i := range MaxQueuedPerChat {
		if _, err := s.Enqueue(ctx, "chat", "alice", "m", nil, 0); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if _, err := s.Enqueue(ctx, "chat", "alice", "m", nil, 0); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("over the cap: %v", err)
	}
	if _, err := s.Enqueue(ctx, "chat", "alice", "   ", nil, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blank: %v", err)
	}
}

func TestStore_CredentialWaitClaimedOnce(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	w := Wait{ChatID: "chat", MessageID: "m1", UserID: "alice", AgentID: "agent", Provider: "ANTHROPIC"}
	if err := s.AddWait(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := s.AddWait(ctx, w); err != nil {
		t.Fatalf("a second refusal refreshes the same wait: %v", err)
	}
	if waits, _ := s.ChatWaits(ctx, "chat"); len(waits) != 1 || waits[0].Provider != "ANTHROPIC" {
		t.Fatalf("waits: %+v", waits)
	}
	first, _ := s.ClaimWait(ctx, "chat", "m1")
	second, _ := s.ClaimWait(ctx, "chat", "m1")
	if !first || second {
		t.Fatalf("claims %v %v, want exactly one", first, second)
	}
	if err := s.ReleaseWait(ctx, "chat", "m1"); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.ClaimWait(ctx, "chat", "m1"); !again {
		t.Fatal("a released wait must be claimable")
	}
	if err := s.DeleteWait(ctx, "chat", "m1"); err != nil {
		t.Fatal(err)
	}
	if waits, _ := s.WaitingWaits(ctx, 10); len(waits) != 0 {
		t.Fatalf("deleted wait still listed: %+v", waits)
	}
}
