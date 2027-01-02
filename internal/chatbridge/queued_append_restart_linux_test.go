//go:build linux

package chatbridge

import (
	"log/slog"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/crewship-ai/crewship/internal/conversation"
)

// failSync makes every fsync of the chat's open transcript fail once the next
// record is written. An O_PATH descriptor of the same file answers stat but
// refuses fsync, also when it is retried.
func failSync(t *testing.T, s *conversation.Store) {
	t.Helper()
	write := storeField[writeFunc](t, s, "write")
	files := storeField[map[string]*os.File](t, s, "files")
	*write = func(f *os.File, p []byte) (int, error) {
		*write = (*os.File).Write
		n, err := f.Write(p)
		if err != nil {
			return n, err
		}
		fd, err := unix.Open(f.Name(), unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			// f.Name is relative to the opened store folder.
			fd, err = unix.Open(storeTranscriptPath(t, s), unix.O_PATH|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			t.Error(err)
			return n, nil
		}
		_ = f.Close()
		(*files)[appendChat] = os.NewFile(uintptr(fd), f.Name())
		return n, nil
	}
}

func storeTranscriptPath(t *testing.T, s *conversation.Store) string {
	return *storeField[string](t, s, "basePath") + "/conversations/" + appendChat + ".jsonl"
}

// The message is written, but its fsync fails, and so does every retry until
// the restart.
func TestQueuedAppendRestart_FailedSync(t *testing.T) {
	c := newAppendCase(t, newDedupeFixture(t))
	c.enqueue(t)
	failSync(t, c.conv)
	c.start(t)
	if !(*storeField[map[string]bool](t, c.conv, "pendingClose"))[appendChat] {
		t.Fatal("the fsync did not fail")
	}
	c.checkHeld(t, "fsync failed")
	for range 2 {
		if err := c.conv.SyncSession(t.Context(), appendChat); err == nil {
			t.Fatal("a retried fsync reported success")
		}
		c.checkHeld(t, "fsync retried")
	}
	c.mustRestart(t)
	c.checkSettled(t, true)
}

// The restart finds the message, but the fsync of its note fails, twice.
func TestQueuedAppendRestart_FailedSyncOfNotRunNote(t *testing.T) {
	c := newAppendCase(t, newDedupeFixture(t))
	c.enqueue(t)
	failSync(t, c.conv)
	c.start(t)

	c.conv = conversation.NewStore(c.dir, slog.Default())
	failSync(t, c.conv)
	c.b, c.store = c.bridge(c.ctr)
	for range 2 {
		if err := c.b.RecoverQueueAfterRestart(t.Context()); err == nil {
			t.Fatal("the restart ignored a failed fsync")
		}
		c.checkHeld(t, "note not durable")
	}
	c.mustRestart(t)
	c.checkSettled(t, true)
}
