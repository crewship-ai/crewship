//go:build unix

package chatbridge

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Interrupt DeleteSaved inside SQLite, after the real bridge wrote and synced the JSONL turn.
func TestQueuedAppendCrashRecovery(t *testing.T) {
	const env = "CREWSHIP_TEST_QUEUED_APPEND_CRASH_DIR"
	const exitCode = 74
	if dir := os.Getenv(env); dir != "" {
		sqlite.MustRegisterScalarFunction("crash_before_dequeue", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			os.Exit(exitCode)
			return nil, nil
		})
		db, err := database.Open(filepath.Join(dir, "queue.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec("CREATE TEMP TRIGGER crash BEFORE DELETE ON main.chat_queued_messages BEGIN SELECT crash_before_dequeue(); END"); err != nil {
			t.Fatal(err)
		}
		fixture := &dedupeFixture{t: t, db: db, dir: dir, conv: conversation.NewStore(dir, slog.Default())}
		b, _ := fixture.bridge(&countingFailContainer{})
		if !b.AgentRunLock().TryStart("agent-1") {
			t.Fatal("cannot hold agent")
		}
		mustQueue(t, b.HandleChatMessage(t.Context(), "user-1", "chat-d1", "queued", func(ws.ChatEvent) {}, withID("queued-crash", true)))
		b.AgentRunLock().End("agent-1")
		b.WakeAgentMailbox("agent-1")
		select {
		case <-time.After(15 * time.Second):
			t.Fatal("queued send never reached DeleteSaved")
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "queue.sqlite")
	db := testutil.MigratedDBAt(t, path)
	seedDedupeDB(t, db)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestQueuedAppendCrashRecovery$")
	cmd.Env = append(os.Environ(), env+"="+dir)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != exitCode {
		t.Fatalf("missed crash boundary: %v\n%s", err, output)
	}
	reopened, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	f := &dedupeFixture{t: t, db: reopened, dir: dir, conv: conversation.NewStore(dir, slog.Default())}
	ctr := &countingFailContainer{}
	b, store := f.bridge(ctr)
	before := userTurnIDs(f.conv, "chat-d1")
	if len(before) != 1 {
		t.Fatalf("durable transcript before recovery: %v", before)
	}
	for range 2 {
		if err := b.RecoverQueueAfterRestart(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	items, err := store.List(t.Context(), "chat-d1")
	if err != nil || len(items) != 0 {
		t.Fatalf("already saved item remains runnable or paused: %+v %v", items, err)
	}
	dup := mustDuplicate(t, b.HandleChatMessage(t.Context(), "user-1", "chat-d1", "queued", func(ws.ChatEvent) {}, withID("queued-crash", true)), ws.AcceptedStatusSaved)
	after := userTurnIDs(f.conv, "chat-d1")
	if len(after) != 1 || after[0] != before[0] || dup.MessageID != before[0] || ctr.starts.Load() != 0 {
		t.Fatalf("retry: turns %v receipt %+v starts %d", after, dup, ctr.starts.Load())
	}
	messages, err := f.conv.ReadTranscript(t.Context(), "chat-d1")
	if err != nil || len(messages) != 2 || messages[1].ID != "notrun-"+before[0] {
		t.Fatalf("interrupted turn after two boots: %+v %v", messages, err)
	}
}

func TestMailboxEnqueueIncludesAgentAtInsert(t *testing.T) {
	f := newDedupeFixture(t)
	ctr := &countingFailContainer{}
	b, s := f.bridge(ctr)
	if _, err := f.db.Exec("CREATE TRIGGER require_mailbox_owner BEFORE INSERT ON chat_queued_messages WHEN NEW.agent_id = '' BEGIN SELECT RAISE(ABORT,'missing mailbox owner on insert'); END"); err != nil {
		t.Fatal(err)
	}
	release := holdFailingMailbox(t, b, ctr, "chat-d1")
	queued := mustQueue(t, b.HandleChatMessage(t.Context(), "user-1", "chat-d1", "first", func(ws.ChatEvent) {}, withID("first", true)))
	item, err := s.Get(t.Context(), "chat-d1", queued.ItemID)
	if err != nil || item.AgentID != "agent-1" {
		t.Fatalf("accepted row: %+v %v", item, err)
	}
	release()
	assertMailboxSaved(t, s, "chat-d1", "first", queued.ItemID)
}

func TestQueuedRestartIsolatesUnreadableTranscript(t *testing.T) {
	for _, bad := range []string{"chat-d1", "chat-d2"} {
		t.Run(bad, func(t *testing.T) {
			ctx := t.Context()
			f := newDedupeFixture(t)
			ctr := &countingFailContainer{}
			b, s := f.bridge(ctr)
			ids := map[string]string{}
			for _, chat := range []string{"chat-d1", "chat-d2"} {
				it, _, err := s.EnqueueItem(ctx, chatqueue.NewItem{ChatID: chat, UserID: "user-1", Content: "saved", ClientMessageID: "client"})
				if err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ClaimNext(ctx, chat); err != nil || !ok {
					t.Fatalf("claim: %v %v", ok, err)
				}
				ids[chat] = it.ID
				if err := f.conv.Append(ctx, chat, conversation.Message{ID: queuedMessageID(it.ID), Role: conversation.RoleUser, AuthorUserID: "user-1", Content: "saved"}); err != nil {
					t.Fatal(err)
				}
				if err := f.conv.SyncSession(ctx, chat); err != nil {
					t.Fatal(err)
				}
			}
			good := "chat-d1"
			if good == bad {
				good = "chat-d2"
			}
			if _, _, err := s.ReserveSend(ctx, good, "user-1", "unwritten"); err != nil {
				t.Fatal(err)
			}
			if err := s.AddWait(ctx, chatqueue.Wait{ChatID: good, MessageID: "waiting", UserID: "user-1", AgentID: "agent-1", Provider: "provider"}); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.ClaimWait(ctx, good, "waiting"); err != nil || !ok {
				t.Fatalf("claim wait %v %v", ok, err)
			}
			path := filepath.Join(f.dir, "conversations", bad+".jsonl")
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if err := b.RecoverQueueAfterRestart(ctx); err == nil {
				t.Fatal("unreadable transcript reported as recovered")
			}
			if _, err := s.Get(ctx, good, ids[good]); !errors.Is(err, chatqueue.ErrNotFound) {
				t.Fatalf("healthy queue item: %v", err)
			}
			if _, found, err := s.AcceptedSend(ctx, good, "user-1", "unwritten"); err != nil || found {
				t.Fatalf("pending reservation: found %v err %v", found, err)
			}
			waits, err := s.WaitingWaits(ctx, 10)
			if err != nil || len(waits) != 1 || waits[0].ChatID != good {
				t.Fatalf("credential wait not recovered: %+v %v", waits, err)
			}
			if _, ok, err := s.ClaimNext(ctx, bad); err != nil || ok {
				t.Fatalf("unsafe claim: %v %v", ok, err)
			}
			if _, err := s.Promote(ctx, bad, ids[bad], "user-1"); !errors.Is(err, chatqueue.ErrNotFound) {
				t.Fatalf("unsafe manual replay: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".saved", path); err != nil {
				t.Fatal(err)
			}
			if err := b.RecoverQueueAfterRestart(ctx); err != nil {
				t.Fatal(err)
			}
			for chat, id := range ids {
				rows, err := s.List(ctx, chat)
				if err != nil || len(rows) != 0 {
					t.Fatalf("%s queue %+v %v", chat, rows, err)
				}
				turns := userTurnIDs(f.conv, chat)
				if len(turns) != 1 || turns[0] != queuedMessageID(id) {
					t.Fatalf("%s turns %+v", chat, turns)
				}
			}
			if ctr.starts.Load() != 0 {
				t.Fatalf("unexpected runtime starts: %d", ctr.starts.Load())
			}
		})
	}
}

// cancelMirrorWrite lets the context end between the append and its fsync. A
// cancellation no longer cuts a save off, the caller's deadline does.
type cancelMirrorWrite struct{ ctx context.Context }

func (w cancelMirrorWrite) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("conversation search mirror write failed")) {
		<-w.ctx.Done()
		time.Sleep(20 * time.Millisecond) // the save's own timer has the same deadline
	}
	return len(p), nil
}

func TestQueuedAppendSyncFailureCannotReplay(t *testing.T) {
	f := newDedupeFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// The mirror runs after the real JSONL append and before its fsync.
	f.conv = conversation.NewStore(f.dir, slog.New(slog.NewTextHandler(cancelMirrorWrite{ctx}, nil)), conversation.WithDB(f.db.DB))
	if _, err := f.db.Exec("CREATE TRIGGER stop_mirror BEFORE INSERT ON conversation_messages BEGIN SELECT RAISE(ABORT,'test mirror failure'); END"); err != nil {
		t.Fatal(err)
	}
	ctr := &countingFailContainer{}
	b, s := f.bridge(ctr)
	it, _, err := s.EnqueueItem(ctx, chatqueue.NewItem{ChatID: "chat-d1", UserID: "user-1", Content: "sync failure", ClientMessageID: "client"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimNext(ctx, it.ChatID); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	err = b.HandleChatMessage(ctx, it.UserID, it.ChatID, it.Content, func(ws.ChatEvent) {}, ws.ChatMessageOption{QueuedItemID: it.ID})
	if !errors.Is(err, errQueuedAppendUnsettled) {
		t.Fatalf("ambiguous append allowed normal queue release: %v", err)
	}
	if _, err := s.Promote(t.Context(), it.ChatID, it.ID, it.UserID); !errors.Is(err, chatqueue.ErrNotFound) {
		t.Fatalf("unsafe manual retry %v", err)
	}
	if _, err := f.db.Exec("DROP TRIGGER stop_mirror"); err != nil {
		t.Fatal(err)
	}
	if err := b.RecoverQueueAfterRestart(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := s.List(t.Context(), it.ChatID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("queue %+v %v", rows, err)
	}
	turns := userTurnIDs(f.conv, it.ChatID)
	if len(turns) != 1 || turns[0] != queuedMessageID(it.ID) || ctr.starts.Load() != 0 {
		t.Fatalf("turns %v starts %d", turns, ctr.starts.Load())
	}
}

// A crash while the queued message was being saved leaves its record cut short
// at the end. The run starts only after the record is saved and the item is
// gone from the queue, so the item is safe to offer again.
func TestQueuedRestartSettlesTornTranscript(t *testing.T) {
	for _, tc := range []struct {
		lost  int
		saved bool
	}{{1, true}, {8, false}} {
		t.Run(fmt.Sprintf("missing_%d_bytes", tc.lost), func(t *testing.T) {
			ctx := t.Context()
			f := newDedupeFixture(t)
			ctr := &countingFailContainer{}
			_, s := f.bridge(ctr)
			const chat = "chat-d1"
			it, _, err := s.EnqueueItem(ctx, chatqueue.NewItem{ChatID: chat, UserID: "user-1", Content: "message", ClientMessageID: "retry"})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.ClaimNext(ctx, chat); err != nil || !ok {
				t.Fatalf("claim %v %v", ok, err)
			}
			for _, m := range []conversation.Message{
				{ID: "earlier", Role: conversation.RoleUser, Content: "earlier"},
				{ID: queuedMessageID(it.ID), Role: conversation.RoleUser, AuthorUserID: "user-1", Content: "message"},
			} {
				if err := f.conv.Append(ctx, chat, m); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(f.dir, "conversations", chat+".jsonl")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, original[:len(original)-tc.lost], 0600); err != nil {
				t.Fatal(err)
			}
			want := []string{"earlier"}
			if tc.saved {
				want = append(want, queuedMessageID(it.ID), "notrun-"+queuedMessageID(it.ID))
			}
			check := func(when string) {
				t.Helper()
				msgs, err := f.conv.ReadTranscript(ctx, chat)
				if err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				var got []string
				for _, m := range msgs {
					got = append(got, m.ID)
				}
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("%s: transcript %v, want %v", when, got, want)
				}
				item, err := s.Get(ctx, chat, it.ID)
				if tc.saved {
					if !errors.Is(err, chatqueue.ErrNotFound) {
						t.Fatalf("%s: saved message still queued: %+v %v", when, item, err)
					}
				} else if err != nil || item.State != chatqueue.StatePaused || item.Content != "message" {
					t.Fatalf("%s: unsaved message must wait for its sender: %+v %v", when, item, err)
				}
				if _, ok, err := s.ClaimNext(ctx, chat); err != nil || ok {
					t.Fatalf("%s: automatic replay: %v %v", when, ok, err)
				}
				a, found, err := s.AcceptedSend(ctx, chat, "user-1", "retry")
				if err != nil || !found || (a.MessageID != "") != tc.saved {
					t.Fatalf("%s: receipt %+v %v %v", when, a, found, err)
				}
			}
			for i := range 2 {
				f.conv = conversation.NewStore(f.dir, slog.Default())
				restarted, _ := f.bridge(ctr)
				if err := restarted.RecoverQueueAfterRestart(ctx); err != nil {
					t.Fatalf("restart %d: %v", i, err)
				}
				check(fmt.Sprintf("restart %d", i))
			}
			aside, err := os.ReadFile(path + ".incomplete")
			if tc.saved {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("whole record set aside: %q %v", aside, err)
				}
			} else if start := bytes.IndexByte(original, '\n') + 1; err != nil || string(aside) != string(original[start:len(original)-tc.lost])+"\n" {
				t.Fatalf("set aside %q, %v", aside, err)
			}
			if err := f.conv.Append(ctx, chat, conversation.Message{ID: "later", Role: conversation.RoleUser, Content: "later"}); err != nil {
				t.Fatalf("chat still refuses messages: %v", err)
			}
			want = append(want, "later")
			check("after a new message")
			if ctr.starts.Load() != 0 {
				t.Fatal("unexpected runtime start")
			}
		})
	}
}

// Damage before the last record is not an interrupted append: nothing may
// change it, and the message it leaves uncertain must not run again.
func TestQueuedRestartPreservesDamagedTranscript(t *testing.T) {
	for _, lost := range []int{1, 8} {
		t.Run(fmt.Sprintf("earlier_record_missing_%d_bytes", lost), func(t *testing.T) {
			ctx := t.Context()
			f := newDedupeFixture(t)
			ctr := &countingFailContainer{}
			_, s := f.bridge(ctr)
			ids := map[string]string{}
			for _, chat := range []string{"chat-d1", "chat-d2"} {
				it, _, err := s.EnqueueItem(ctx, chatqueue.NewItem{ChatID: chat, UserID: "user-1", Content: "message", ClientMessageID: "retry"})
				if err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ClaimNext(ctx, chat); err != nil || !ok {
					t.Fatalf("claim %v %v", ok, err)
				}
				ids[chat] = it.ID
				if err := f.conv.Append(ctx, chat, conversation.Message{ID: "earlier", Role: conversation.RoleUser, Content: "earlier"}); err != nil {
					t.Fatal(err)
				}
				if err := f.conv.Append(ctx, chat, conversation.Message{ID: queuedMessageID(it.ID), Role: conversation.RoleUser, AuthorUserID: "user-1", Content: "message"}); err != nil {
					t.Fatal(err)
				}
				if err := f.conv.SyncSession(ctx, chat); err != nil {
					t.Fatal(err)
				}
			}
			const bad, good = "chat-d1", "chat-d2"
			path := filepath.Join(f.dir, "conversations", bad+".jsonl")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			end := bytes.IndexByte(original, '\n')
			damaged := append(append([]byte(nil), original[:end-lost]...), original[end:]...)
			if err := os.WriteFile(path, damaged, 0600); err != nil {
				t.Fatal(err)
			}
			for i := range 2 {
				f.conv = conversation.NewStore(f.dir, slog.Default())
				restarted, _ := f.bridge(ctr)
				if err := restarted.RecoverQueueAfterRestart(ctx); err == nil {
					t.Errorf("restart %d accepted incomplete history", i)
				}
				raw, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(raw, damaged) {
					t.Fatalf("restart %d damaged bytes changed: %q, %v", i, raw, err)
				}
				q, err := s.Get(ctx, bad, ids[bad])
				if err != nil || q.State != chatqueue.StateStarting {
					t.Fatalf("uncertain item %+v %v", q, err)
				}
				if _, ok, err := s.ClaimNext(ctx, bad); err != nil || ok {
					t.Fatalf("automatic replay: %v %v", ok, err)
				}
				if _, err := s.Promote(ctx, bad, ids[bad], "user-1"); !errors.Is(err, chatqueue.ErrNotFound) {
					t.Fatalf("manual replay: %v", err)
				}
				a, found, err := s.AcceptedSend(ctx, bad, "user-1", "retry")
				if err != nil || !found || a.MessageID != "" {
					t.Fatalf("uncertain saved receipt: %+v %v", a, err)
				}
				if _, err := s.Get(ctx, good, ids[good]); !errors.Is(err, chatqueue.ErrNotFound) {
					t.Fatalf("healthy chat blocked: %v", err)
				}
			}
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			f.conv = conversation.NewStore(f.dir, slog.Default())
			repaired, _ := f.bridge(ctr)
			if err := repaired.RecoverQueueAfterRestart(ctx); err != nil {
				t.Fatal(err)
			}
			for chat, id := range ids {
				msgs, err := f.conv.ReadTranscript(ctx, chat)
				if err != nil || len(msgs) != 3 || msgs[1].ID != queuedMessageID(id) || msgs[2].ID != "notrun-"+queuedMessageID(id) {
					t.Fatalf("repaired %s: %+v %v", chat, msgs, err)
				}
				a, found, err := s.AcceptedSend(ctx, chat, "user-1", "retry")
				if err != nil || !found || a.MessageID != msgs[1].ID {
					t.Fatalf("repaired receipt: %+v %v", a, err)
				}
			}
			if ctr.starts.Load() != 0 {
				t.Fatal("unexpected runtime start")
			}
		})
	}
}
