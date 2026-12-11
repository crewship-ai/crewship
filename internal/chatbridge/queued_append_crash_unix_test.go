//go:build unix

package chatbridge

import (
	"database/sql/driver"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
	"modernc.org/sqlite"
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
	b, s := f.bridge(&countingFailContainer{})
	if _, err := f.db.Exec("CREATE TRIGGER require_mailbox_owner BEFORE INSERT ON chat_queued_messages WHEN NEW.agent_id = '' BEGIN SELECT RAISE(ABORT,'missing mailbox owner on insert'); END"); err != nil {
		t.Fatal(err)
	}
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("cannot hold agent")
	}
	defer b.AgentRunLock().End("agent-1")
	queued := mustQueue(t, b.HandleChatMessage(t.Context(), "user-1", "chat-d1", "first", func(ws.ChatEvent) {}, withID("first", true)))
	item, err := s.Get(t.Context(), "chat-d1", queued.ItemID)
	if err != nil || item.AgentID != "agent-1" {
		t.Fatalf("accepted row: %+v %v", item, err)
	}
}
