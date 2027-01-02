//go:build unix

package chatbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

func TestSendDedupe_RestartDuringDirectAppend(t *testing.T) {
	if dir := os.Getenv("CREWSHIP_TEST_DIRECT_APPEND_CRASH_DIR"); dir != "" {
		runDirectAppendCrashChild(t, dir)
		return
	}
	for _, saved := range []bool{false, true} {
		t.Run(fmt.Sprintf("transcript_saved_%t", saved), func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "chat.sqlite")
			db := testutil.MigratedDBAt(t, dbPath)
			seedDedupeDB(t, db)

			childCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(childCtx, os.Args[0], "-test.run=^TestSendDedupe_RestartDuringDirectAppend$")
			cmd.Env = append(os.Environ(), "CREWSHIP_TEST_DIRECT_APPEND_CRASH_DIR="+dir,
				fmt.Sprintf("CREWSHIP_TEST_DIRECT_APPEND_CRASH_SAVED=%t", saved))
			output, err := cmd.CombinedOutput()
			// CommandContext also sends SIGKILL on timeout. That is not
			// evidence that the child killed itself at the write boundary.
			if childCtx.Err() != nil {
				t.Fatalf("crash child interrupted by parent: %v\n%s", childCtx.Err(), output)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || !bytes.Contains(output, []byte("reached direct append crash boundary")) {
				t.Fatalf("child did not die at the write boundary: %v\n%s", err, output)
			}
			status, ok := exit.Sys().(syscall.WaitStatus)
			if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
				t.Fatalf("expected SIGKILL at the write boundary: %v\n%s", err, output)
			}
			reopened, err := database.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			fixture := &dedupeFixture{t: t, db: reopened, conv: conversation.NewStore(dir, slog.Default()), dir: dir}
			container := &countingFailContainer{}
			restarted, _ := fixture.bridge(container)
			if err := restarted.RecoverQueueAfterRestart(ctx); err != nil {
				t.Fatal(err)
			}
			send := func() error {
				return restarted.HandleChatMessage(ctx, "user-1", "chat-d1", "message", func(ws.ChatEvent) {}, withID("before-crash", false))
			}
			if !saved {
				_ = send() // The fake container fails after the user turn is saved.
			}
			duplicate := mustDuplicate(t, send(), ws.AcceptedStatusSaved)
			ids := userTurnIDs(fixture.conv, "chat-d1")
			if len(ids) != 1 || duplicate.MessageID != ids[0] {
				t.Fatalf("transcript turns %v, duplicate %+v", ids, duplicate)
			}
			if saved {
				messages, err := fixture.conv.ReadTranscript(ctx, "chat-d1")
				if err != nil || len(messages) != 2 || messages[1].ID != "notrun-"+ids[0] {
					t.Fatalf("interrupted turn is not visible: %+v, %v", messages, err)
				}
			}
			wantStarts := int32(1)
			if saved {
				wantStarts = 0
			}
			if got := container.starts.Load(); got != wantStarts {
				t.Fatalf("started %d runtimes, want %d", got, wantStarts)
			}
		})
	}
}

// runDirectAppendCrashChild stages the two real on-disk crash
// boundaries without running shutdown hooks or closing the database.
func runDirectAppendCrashChild(t *testing.T, dir string) {
	t.Helper()
	db, err := database.Open(filepath.Join(dir, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store := chatqueue.NewStore(db.DB)
	reservation, _, err := store.ReserveSend(ctx, "chat-d1", "user-1", "before-crash")
	if err != nil || reservation == "" {
		t.Fatalf("reserve: %q, %v", reservation, err)
	}
	const messageID = "message-before-crash"
	if err := store.PrepareDirectSend(ctx, reservation, messageID); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("CREWSHIP_TEST_DIRECT_APPEND_CRASH_SAVED") == "true" {
		conv := conversation.NewStore(dir, slog.Default())
		if err := conv.Append(ctx, "chat-d1", conversation.Message{
			ID: messageID, Role: conversation.RoleUser, Content: "message", AuthorUserID: "user-1",
		}); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("reached direct append crash boundary")
	if err := self.Kill(); err != nil {
		t.Fatal(err)
	}
	// Darwin can return from Kill before delivering the signal. Never
	// return to the test runner or close the database in that window.
	<-ctx.Done()
	t.Fatal(ctx.Err())
}
