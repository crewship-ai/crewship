//go:build unix

package chatbridge

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"unsafe"

	"modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A queued message whose save failed, or was cut by a crash, must after a
// restart be either saved once or waiting for its sender, never both, never
// neither, and it must not run on its own.

const (
	appendChat = "chat-d1"
	appendText = "message whose save fails"
	behindText = "message behind it"
)

// storeField gives access to an unexported field of a conversation store, so
// a test can make the disk fail under the real bridge and the real store.
func storeField[T any](t *testing.T, s *conversation.Store, name string) *T {
	t.Helper()
	v := reflect.ValueOf(s).Elem().FieldByName(name)
	if !v.IsValid() || v.Type() != reflect.TypeFor[T]() {
		t.Fatalf("conversation.Store has no field %s of the expected type", name)
	}
	return (*T)(unsafe.Pointer(v.UnsafeAddr()))
}

type writeFunc = func(*os.File, []byte) (int, error)

// failWrite makes the next transcript write store only cut(len) bytes and
// report a full disk. Later writes work.
func failWrite(t *testing.T, s *conversation.Store, cut func(int) int) {
	t.Helper()
	write := storeField[writeFunc](t, s, "write")
	*write = func(f *os.File, p []byte) (int, error) {
		*write = (*os.File).Write
		n, err := f.Write(p[:cut(len(p))])
		return n, errors.Join(syscall.ENOSPC, err)
	}
}

func failTruncate(t *testing.T, s *conversation.Store) {
	t.Helper()
	*storeField[func(*os.File, int64) error](t, s, "truncate") = func(*os.File, int64) error { return syscall.EIO }
}

// appendCase is one queued message on its way through failures and restarts.
type appendCase struct {
	*dedupeFixture
	ctr    *countingFailContainer
	b      *Bridge
	store  *chatqueue.Store
	id     string
	behind string
}

func newAppendCase(t *testing.T, f *dedupeFixture) *appendCase {
	t.Helper()
	c := &appendCase{dedupeFixture: f, ctr: &countingFailContainer{}}
	c.b, c.store = f.bridge(c.ctr)
	return c
}

// enqueue saves an earlier turn and queues the message and one behind it.
func (c *appendCase) enqueue(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	if err := c.conv.Append(ctx, appendChat, conversation.Message{ID: "earlier", Role: conversation.RoleUser, AuthorUserID: "user-1", Content: "earlier"}); err != nil {
		t.Fatal(err)
	}
	if err := c.conv.SyncSession(ctx, appendChat); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		text, client string
		id           *string
	}{{appendText, "client-1", &c.id}, {behindText, "client-2", &c.behind}} {
		it, _, err := c.store.EnqueueItem(ctx, chatqueue.NewItem{ChatID: appendChat, UserID: "user-1", Content: m.text, ClientMessageID: m.client})
		if err != nil {
			t.Fatal(err)
		}
		*m.id = it.ID
	}
}

// start runs the message the way "Send now" does and returns when the turn
// has ended.
func (c *appendCase) start(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	authority := encodeAuthority(c.b.currentAuthority(ctx, "user-1", appendChat, nil))
	if _, err := c.store.PromoteWithAuthority(ctx, appendChat, c.id, "user-1", authority); err != nil {
		t.Fatal(err)
	}
	item, ok, _, err := c.b.claimWhileIdle(ctx, appendChat)
	if err != nil || !ok || item.ID != c.id {
		t.Fatalf("claim = %+v, %v, %v", item, ok, err)
	}
	c.b.runQueuedItem(item)
}

// restart drops every open file and in-memory state, as a new process does.
func (c *appendCase) restart(t *testing.T) error {
	t.Helper()
	c.conv = conversation.NewStore(c.dir, slog.Default())
	c.b, c.store = c.bridge(c.ctr)
	return c.b.RecoverQueueAfterRestart(t.Context())
}

func (c *appendCase) mustRestart(t *testing.T) {
	t.Helper()
	if err := c.restart(t); err != nil {
		t.Fatalf("restart: %v", err)
	}
}

// turns counts the messages of the transcript with this id.
func (c *appendCase) turns(t *testing.T, id string) int {
	t.Helper()
	msgs, err := c.conv.ReadTranscript(t.Context(), appendChat)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range msgs {
		if m.ID == id {
			n++
		}
	}
	return n
}

// checkHeld: the outcome is unknown, so nothing may run or resend it yet.
func (c *appendCase) checkHeld(t *testing.T, when string) {
	t.Helper()
	ctx := t.Context()
	it, err := c.store.Get(ctx, appendChat, c.id)
	if err != nil || it.State != chatqueue.StateStarting || it.Content != appendText || it.UserID != "user-1" {
		t.Fatalf("%s: item %+v %v, want it held", when, it, err)
	}
	if _, err := c.store.Promote(ctx, appendChat, c.id, "user-1"); !errors.Is(err, chatqueue.ErrNotFound) {
		t.Fatalf("%s: a second send was allowed: %v", when, err)
	}
	c.checkIdle(t, when)
}

func (c *appendCase) checkIdle(t *testing.T, when string) {
	t.Helper()
	if it, ok, err := c.store.ClaimNext(t.Context(), appendChat); err != nil || ok {
		t.Fatalf("%s: a message would run on its own: %+v %v", when, it, err)
	}
	if n := c.ctr.starts.Load(); n != 0 {
		t.Fatalf("%s: %d runs started", when, n)
	}
}

// checkSettled: the message exists exactly once, whole and with its author,
// and nothing runs on its own. Repeated restarts change nothing. A message
// that was not saved then runs once when its sender chooses Send now.
func (c *appendCase) checkSettled(t *testing.T, saved bool) {
	t.Helper()
	ctx := t.Context()
	turn := queuedMessageID(c.id)
	for i := range 3 {
		when := fmt.Sprintf("after %d more restarts", i)
		if i > 0 {
			c.mustRestart(t)
		}
		it, err := c.store.Get(ctx, appendChat, c.id)
		if saved {
			if !errors.Is(err, chatqueue.ErrNotFound) {
				t.Fatalf("%s: a saved message is still queued: %+v %v", when, it, err)
			}
			if a, b := c.turns(t, turn), c.turns(t, "notrun-"+turn); a != 1 || b != 1 {
				t.Fatalf("%s: %d turns and %d not-run notes, want one of each", when, a, b)
			}
		} else {
			if err != nil || it.State != chatqueue.StatePaused || it.Content != appendText || it.UserID != "user-1" {
				t.Fatalf("%s: item %+v %v, want it waiting for its sender", when, it, err)
			}
			if a, b := c.turns(t, turn), c.turns(t, "notrun-"+turn); a != 0 || b != 0 {
				t.Fatalf("%s: %d turns and %d not-run notes of an unsaved message", when, a, b)
			}
		}
		if n := c.turns(t, "earlier"); n != 1 {
			t.Fatalf("%s: earlier turn found %d times", when, n)
		}
		behind, err := c.store.Get(ctx, appendChat, c.behind)
		if err != nil || behind.State != chatqueue.StatePaused || behind.Content != behindText {
			t.Fatalf("%s: message behind it %+v %v", when, behind, err)
		}
		c.checkIdle(t, when)

		// The client repeats a send it got no answer for.
		status := ws.AcceptedStatusQueued
		if saved {
			status = ws.AcceptedStatusSaved
		}
		dup := mustDuplicate(t, c.b.HandleChatMessage(ctx, "user-1", appendChat, appendText, func(ws.ChatEvent) {}, withID("client-1", true)), status)
		if saved && dup.MessageID != turn {
			t.Fatalf("%s: repeated send answered %+v", when, dup)
		}
		c.checkIdle(t, when)
	}
	if saved {
		return
	}
	c.start(t)
	if n, starts := c.turns(t, turn), c.ctr.starts.Load(); n != 1 || starts != 1 {
		t.Fatalf("Send now: %d turns, %d runs, want one of each", n, starts)
	}
	if _, err := c.store.Get(ctx, appendChat, c.id); !errors.Is(err, chatqueue.ErrNotFound) {
		t.Fatalf("Send now left the message queued: %v", err)
	}
}

var writeCuts = []struct {
	name string
	cut  func(int) int
	// whole: all of the record is there, so a restart finds it saved unless
	// the failed write was taken back.
	whole bool
}{
	{"nothing", func(int) int { return 0 }, false},
	{"one byte", func(int) int { return 1 }, false},
	{"half", func(n int) int { return n / 2 }, false},
	{"all but two bytes", func(n int) int { return n - 2 }, false},
	{"all but the line end", func(n int) int { return n - 1 }, true},
	{"everything", func(n int) int { return n }, true},
}

func TestQueuedAppendRestart_FailedWrite(t *testing.T) {
	for _, w := range writeCuts {
		for _, truncateFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("wrote %s, truncate fails %v", w.name, truncateFails), func(t *testing.T) {
				c := newAppendCase(t, newDedupeFixture(t))
				c.enqueue(t)
				failWrite(t, c.conv, w.cut)
				if truncateFails {
					failTruncate(t, c.conv)
				}
				c.start(t)
				c.checkHeld(t, "before the restart")
				c.mustRestart(t)
				c.checkSettled(t, w.whole && truncateFails)
			})
		}
	}
}

// The restart finds the fragment but cannot set it aside: it must not guess.
func TestQueuedAppendRestart_FragmentCannotBeRemoved(t *testing.T) {
	c := newAppendCase(t, newDedupeFixture(t))
	c.enqueue(t)
	failWrite(t, c.conv, func(n int) int { return n / 2 })
	failTruncate(t, c.conv)
	c.start(t)
	aside := filepath.Join(c.dir, "conversations", appendChat+".jsonl.incomplete")
	if err := os.Mkdir(aside, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.restart(t); err == nil {
			t.Fatal("the restart accepted a transcript it could not settle")
		}
		c.checkHeld(t, "fragment still there")
	}
	if err := os.Remove(aside); err != nil {
		t.Fatal(err)
	}
	c.mustRestart(t)
	c.checkSettled(t, false)
}

// The message is saved, and the disk fills while the restart notes that it
// did not run.
func TestQueuedAppendRestart_FailedNotRunNote(t *testing.T) {
	for _, w := range writeCuts {
		for _, truncateFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("wrote %s, truncate fails %v", w.name, truncateFails), func(t *testing.T) {
				c := newAppendCase(t, newDedupeFixture(t))
				c.enqueue(t)
				failWrite(t, c.conv, func(n int) int { return n })
				failTruncate(t, c.conv)
				c.start(t)

				c.conv = conversation.NewStore(c.dir, slog.Default())
				failWrite(t, c.conv, w.cut)
				if truncateFails {
					failTruncate(t, c.conv)
				}
				c.b, c.store = c.bridge(c.ctr)
				if err := c.b.RecoverQueueAfterRestart(t.Context()); err == nil {
					t.Fatal("the restart ignored a failed note")
				}
				c.checkHeld(t, "note not saved")
				c.mustRestart(t)
				c.checkSettled(t, true)
			})
		}
	}
}

// The process really exits at each step of the save and of the recovery.
func TestQueuedAppendRestart_Crash(t *testing.T) {
	const (
		envDir   = "CREWSHIP_TEST_APPEND_RESTART_DIR"
		envPoint = "CREWSHIP_TEST_APPEND_RESTART_POINT"
		envItem  = "CREWSHIP_TEST_APPEND_RESTART_ITEM"
		exitCode = 75
	)
	half := func(n int) int { return n / 2 }
	all := func(n int) int { return n }
	points := []struct {
		name     string
		cut      func(int) int // nil: exit inside DeleteSaved
		recovery bool          // exit in the restart that settles a saved message
		saved    bool
	}{
		{"half of the message written", half, false, false},
		{"message written, not synced", all, false, true},
		{"message synced, still queued", nil, false, true},
		{"half of the note written", half, true, true},
		{"note written, not synced", all, true, true},
		{"note synced, still queued", nil, true, true},
	}
	if dir := os.Getenv(envDir); dir != "" {
		for _, p := range points {
			if p.name != os.Getenv(envPoint) {
				continue
			}
			sqlite.MustRegisterScalarFunction("crash_now", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
				os.Exit(exitCode)
				return nil, nil
			})
			db, err := database.Open(filepath.Join(dir, "queue.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			c := newAppendCase(t, &dedupeFixture{t: t, db: db, dir: dir, conv: conversation.NewStore(dir, slog.Default())})
			c.id = os.Getenv(envItem)
			if p.cut == nil {
				if _, err := db.Exec("CREATE TEMP TRIGGER crash BEFORE DELETE ON main.chat_queued_messages BEGIN SELECT crash_now(); END"); err != nil {
					t.Fatal(err)
				}
			} else {
				*storeField[writeFunc](t, c.conv, "write") = func(f *os.File, b []byte) (int, error) {
					_, _ = f.Write(b[:p.cut(len(b))])
					os.Exit(exitCode)
					return 0, nil
				}
			}
			if p.recovery {
				err = c.b.RecoverQueueAfterRestart(t.Context())
			} else {
				c.start(t)
			}
			t.Fatalf("never reached the crash: %v", err)
		}
		t.Fatal("unknown crash point")
	}
	for _, p := range points {
		t.Run(p.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "queue.sqlite")
			db := testutil.MigratedDBAt(t, path)
			seedDedupeDB(t, db)
			c := newAppendCase(t, &dedupeFixture{t: t, db: db, dir: dir, conv: conversation.NewStore(dir, slog.Default())})
			c.enqueue(t)
			if p.recovery {
				failWrite(t, c.conv, all)
				failTruncate(t, c.conv)
				c.start(t)
			}
			c.conv.Close()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestQueuedAppendRestart_Crash$")
			cmd.Env = append(os.Environ(), envDir+"="+dir, envPoint+"="+p.name, envItem+"="+c.id)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != exitCode {
				t.Fatalf("missed the crash: %v\n%s", err, output)
			}
			c.checkHeld(t, "after the crash")
			c.mustRestart(t)
			c.checkSettled(t, p.saved)
		})
	}
}
