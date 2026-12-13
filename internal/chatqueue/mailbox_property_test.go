package chatqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// seedChats adds chats owned by the seeded agent so items can reference them.
func seedChats(t *testing.T, db *sql.DB, agent string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := db.Exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES (?,'ws',?,'alice','CHAT','UI')`, id, agent); err != nil {
			t.Fatalf("seed chat %s: %v", id, err)
		}
	}
}

func seedAgent(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES (?,'ws','crew',?,?)`, id, id, id); err != nil {
		t.Fatalf("seed agent %s: %v", id, err)
	}
}

// Property: many workers race ClaimNext over many chats. In every chat at
// most one item is starting at any moment, items complete in the order they
// were queued, and an item released back to queued is claimed again before
// anything behind it. Run with -race.
func TestStore_ClaimNextConcurrentManyChatsKeepsFIFOAndSingleFlight(t *testing.T) {
	db := queueTestDB(t)
	s := NewStore(db)
	ctx := context.Background()
	const chats, perChat, workers = 6, 5, 24
	chatIDs := make([]string, chats)
	for i := range chatIDs {
		chatIDs[i] = fmt.Sprintf("pc%d", i)
	}
	seedChats(t, db, "agent", chatIDs...)
	order := map[string][]string{}
	for _, chat := range chatIDs {
		for j := range perChat {
			it, err := s.Enqueue(ctx, chat, "alice", fmt.Sprintf("%s-%d", chat, j), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			order[chat] = append(order[chat], it.ID)
		}
	}

	var (
		mu        sync.Mutex
		inflight  = map[string]int{}
		completed = map[string][]string{}
		remaining atomic.Int64
	)
	remaining.Store(chats * perChat)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(seed uint64) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(seed, seed*7+1))
			for spins := 0; remaining.Load() > 0 && spins < 20000; spins++ {
				chat := chatIDs[r.IntN(chats)]
				it, ok, err := s.ClaimNext(ctx, chat)
				if err != nil {
					t.Errorf("claim %s: %v", chat, err)
					return
				}
				if !ok {
					continue
				}
				mu.Lock()
				inflight[chat]++
				if inflight[chat] != 1 {
					t.Errorf("chat %s has %d items starting at once", chat, inflight[chat])
				}
				head := order[chat][len(completed[chat])]
				if it.ID != head {
					t.Errorf("chat %s claimed %q, want the head %q", chat, it.Content, head)
				}
				if it.State != StateStarting {
					t.Errorf("claimed item state %q", it.State)
				}
				mu.Unlock()
				retry := r.IntN(3) == 0
				mu.Lock()
				inflight[chat]--
				if !retry {
					completed[chat] = append(completed[chat], it.ID)
				}
				mu.Unlock()
				if retry {
					if err := s.Release(ctx, chat, it.ID, StateQueued); err != nil {
						t.Errorf("release: %v", err)
					}
					continue
				}
				if err := s.Delete(ctx, chat, it.ID); err != nil {
					t.Errorf("delete: %v", err)
				}
				remaining.Add(-1)
			}
		}(uint64(w + 1))
	}
	wg.Wait()
	if remaining.Load() != 0 {
		t.Fatalf("%d items never completed", remaining.Load())
	}
	for _, chat := range chatIDs {
		if !slices.Equal(completed[chat], order[chat]) {
			t.Errorf("chat %s completed %v, want queue order %v", chat, completed[chat], order[chat])
		}
	}
}

// Many first enqueues of the same client_message_id race: exactly one adds
// the item (the unique index decides), every other caller gets that item
// back as already queued, and the chat holds one row.
func TestStore_EnqueueClientMessageIDConcurrentFirstInsert(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	req := NewItem{ChatID: "chat", UserID: "alice", Content: "race", ClientMessageID: "race-1"}
	const n = 12
	var (
		wg      sync.WaitGroup
		created atomic.Int32
		mu      sync.Mutex
		ids     = map[string]bool{}
	)
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			it, existed, err := s.EnqueueItem(ctx, req)
			if err != nil {
				t.Errorf("enqueue: %v", err)
				return
			}
			if !existed {
				created.Add(1)
			}
			mu.Lock()
			ids[it.ID] = true
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	if created.Load() != 1 || len(ids) != 1 {
		t.Fatalf("%d creators, %d distinct ids; want exactly one item", created.Load(), len(ids))
	}
	if items, _ := s.List(ctx, "chat"); len(items) != 1 || items[0].ClientMessageID != "race-1" {
		t.Fatalf("queue: %+v", items)
	}
}

func TestStore_EnqueueClientMessageIDBounds(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		id      string
		wantErr bool
	}{
		{"empty is no id", "", false},
		{"one byte", "x", false},
		{"exactly the limit", strings.Repeat("a", MaxClientMessageIDBytes), false},
		{"one over the limit", strings.Repeat("b", MaxClientMessageIDBytes+1), true},
		{"multibyte over the limit", strings.Repeat("é", MaxClientMessageIDBytes/2+1), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			it, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "m", ClientMessageID: c.id})
			if c.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want ErrInvalid", err)
				}
				return
			}
			if err != nil || existed || it.ClientMessageID != c.id {
				t.Fatalf("enqueue: %+v %v %v", it, existed, err)
			}
		})
	}
	// Every other invalid input is refused before the id is looked at.
	for _, n := range []NewItem{
		{UserID: "alice", Content: "m", ClientMessageID: "z"},
		{ChatID: "chat", Content: "m", ClientMessageID: "z"},
		{ChatID: "chat", UserID: "alice", Content: "   ", ClientMessageID: "z"},
		{ChatID: "chat", UserID: "alice", Content: "m", MaxTurns: -1, ClientMessageID: "z"},
	} {
		if _, _, err := s.EnqueueItem(ctx, n); !errors.Is(err, ErrInvalid) {
			t.Errorf("EnqueueItem(%+v) = %v, want ErrInvalid", n, err)
		}
	}
}

// A resend whose id is already queued is answered even when the queue is at
// its cap: dedupe comes before the cap, so a lost acknowledgement never turns
// into "queue full".
func TestStore_EnqueueDedupeWinsOverQueueCap(t *testing.T) {
	s := NewStore(queueTestDB(t))
	ctx := context.Background()
	first, _, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "first", ClientMessageID: "keep"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < MaxQueuedPerChat; i++ {
		if _, err := s.Enqueue(ctx, "chat", "alice", fmt.Sprint(i), nil, 0); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	if _, err := s.Enqueue(ctx, "chat", "alice", "over", nil, 0); err == nil {
		t.Fatal("the cap did not hold")
	}
	again, existed, err := s.EnqueueItem(ctx, NewItem{ChatID: "chat", UserID: "alice", Content: "first", ClientMessageID: "keep"})
	if err != nil || !existed || again.ID != first.ID {
		t.Fatalf("resend at the cap: %+v %v %v", again, existed, err)
	}
}

// Property-style: for random queue times across many chats of one agent, the
// mailbox lists the chats by their oldest queued item (ties by chat id),
// honours the limit, and leaves out chats that may not start.
func TestStore_MailboxChatsOrderProperty(t *testing.T) {
	for seed := uint64(1); seed <= 5; seed++ {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			db := queueTestDB(t)
			s := NewStore(db)
			ctx := context.Background()
			r := rand.New(rand.NewPCG(seed, seed))
			base := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
			const n = 14
			oldest := map[string]time.Time{}
			var chats []string
			for i := range n {
				chats = append(chats, fmt.Sprintf("mb%02d", i))
			}
			seedChats(t, db, "agent", chats...)
			for _, chat := range chats {
				for range 1 + r.IntN(3) {
					at := base.Add(time.Duration(r.IntN(40)) * time.Second)
					s.now = func() time.Time { return at }
					if _, err := s.Enqueue(ctx, chat, "alice", "m", nil, 0); err != nil {
						t.Fatal(err)
					}
					if o, ok := oldest[chat]; !ok || at.Before(o) {
						oldest[chat] = at
					}
				}
				if err := s.MarkAgentWait(ctx, chat, "agent"); err != nil {
					t.Fatal(err)
				}
			}
			// Hold three chats: one starting, one behind a credential wait,
			// one fully paused. None of them may be listed.
			held := map[string]bool{chats[0]: true, chats[1]: true, chats[2]: true}
			if _, ok, _ := s.ClaimNext(ctx, chats[0]); !ok {
				t.Fatal("claim")
			}
			if err := s.AddWait(ctx, Wait{ChatID: chats[1], MessageID: "w", UserID: "alice", AgentID: "agent"}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.PauseChat(ctx, chats[2]); err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, c := range chats {
				if !held[c] {
					want = append(want, c)
				}
			}
			slices.SortFunc(want, func(a, b string) int {
				if c := oldest[a].Compare(oldest[b]); c != 0 {
					return c
				}
				return strings.Compare(a, b)
			})
			got, err := s.MailboxChats(ctx, "agent", 100)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("mailbox = %v %v\nwant      %v", got, err, want)
			}
			if got, _ := s.MailboxChats(ctx, "agent", 3); !slices.Equal(got, want[:3]) {
				t.Fatalf("limit 3 = %v, want %v", got, want[:3])
			}
			if got, _ := s.MailboxChats(ctx, "agent", 0); !slices.Equal(got, want[:10]) {
				t.Fatalf("limit 0 = %v, want the default 10 %v", got, want[:10])
			}
		})
	}
}

// MarkAgentWait marks queued and starting rows only; a paused row and a row
// queued later stay unmarked. MailboxAgents lists only agents with a queued
// (not merely starting) item.
func TestStore_MarkAgentWaitScopeAndMailboxAgents(t *testing.T) {
	db := queueTestDB(t)
	s := NewStore(db)
	ctx := context.Background()
	seedAgent(t, db, "agent-b")
	if err := s.MarkAgentWait(ctx, "", "agent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty chat: %v", err)
	}
	if err := s.MarkAgentWait(ctx, "chat", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty agent: %v", err)
	}
	if waits, err := s.WaitsForAgent(ctx, "", "agent"); waits || err != nil {
		t.Fatalf("WaitsForAgent with no chat: %v %v", waits, err)
	}
	paused, _ := s.Enqueue(ctx, "chat", "alice", "paused", nil, 0)
	if _, err := s.PauseChat(ctx, "chat"); err != nil {
		t.Fatal(err)
	}
	queued, _ := s.Enqueue(ctx, "chat", "alice", "queued", nil, 0)
	if err := s.MarkAgentWait(ctx, "chat", "agent"); err != nil {
		t.Fatal(err)
	}
	later, _ := s.Enqueue(ctx, "chat", "alice", "later", nil, 0)
	for id, want := range map[string]string{paused.ID: "", queued.ID: "agent", later.ID: ""} {
		it, err := s.Get(ctx, "chat", id)
		if err != nil || it.AgentID != want {
			t.Errorf("item %s agent = %q %v, want %q", it.Content, it.AgentID, err, want)
		}
	}
	// agent-b waits in "other" with its only item starting: not listed.
	if _, err := s.Enqueue(ctx, "other", "alice", "b", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkAgentWait(ctx, "other", "agent-b"); err != nil {
		t.Fatal(err)
	}
	if agents, _ := s.MailboxAgents(ctx); !slices.Equal(agents, []string{"agent", "agent-b"}) {
		t.Fatalf("agents = %v", agents)
	}
	if _, ok, _ := s.ClaimNext(ctx, "other"); !ok {
		t.Fatal("claim other")
	}
	if agents, _ := s.MailboxAgents(ctx); !slices.Equal(agents, []string{"agent"}) {
		t.Fatalf("agents with b starting = %v, want [agent]", agents)
	}
	if held, err := s.HeldByCredentialWait(ctx, "chat"); held || err != nil {
		t.Fatalf("held without a wait: %v %v", held, err)
	}
}

// Restart recovery, table driven over the shapes a chat's queue can have when
// the process stops.
func TestStore_PauseAllAfterRestartTable(t *testing.T) {
	type row struct {
		state  string
		marked bool
	}
	cases := []struct {
		name string
		rows []row
		want []string
	}{
		{"own run queued", []row{{StateQueued, false}}, []string{StatePaused}},
		{"own run starting", []row{{StateStarting, false}}, []string{StatePaused}},
		{"mailbox queued", []row{{StateQueued, true}, {StateQueued, true}}, []string{StateQueued, StateQueued}},
		{"mailbox claim in flight", []row{{StateStarting, true}, {StateQueued, true}}, []string{StateQueued, StateQueued}},
		{"user paused stays paused", []row{{StatePaused, false}, {StateQueued, true}}, []string{StatePaused, StateQueued}},
		{"mixed pauses whole", []row{{StateQueued, true}, {StateQueued, false}, {StateStarting, true}}, []string{StatePaused, StatePaused, StatePaused}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := queueTestDB(t)
			s := NewStore(db)
			ctx := context.Background()
			var ids []string
			for i, r := range c.rows {
				it, err := s.Enqueue(ctx, "chat", "alice", fmt.Sprint(i), nil, 0)
				if err != nil {
					t.Fatal(err)
				}
				agent := ""
				if r.marked {
					agent = "agent"
				}
				if _, err := db.Exec(`UPDATE chat_queued_messages SET state=?, agent_id=? WHERE id=?`, r.state, agent, it.ID); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, it.ID)
			}
			if err := s.PauseAllAfterRestart(ctx); err != nil {
				t.Fatal(err)
			}
			for i, id := range ids {
				it, err := s.Get(ctx, "chat", id)
				if err != nil || it.State != c.want[i] {
					t.Errorf("row %d: state %q %v, want %q", i, it.State, err, c.want[i])
				}
			}
			// Running recovery twice changes nothing more.
			if err := s.PauseAllAfterRestart(ctx); err != nil {
				t.Fatal(err)
			}
			for i, id := range ids {
				if it, _ := s.Get(ctx, "chat", id); it.State != c.want[i] {
					t.Errorf("second recovery moved row %d to %q", i, it.State)
				}
			}
		})
	}
}
