//go:build linux

package conversation

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFailedAppendReportsSyncAndKeepsDescriptor(t *testing.T) {
	for _, tc := range []struct{ name, path, operation string }{{"tail check", "", "not a regular file"}, {"write", "/proc/self/status", "write"}} {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			store := NewStore(t.TempDir(), slog.New(slog.NewTextHandler(&log, nil)))
			var f *os.File
			var err error
			if tc.path == "" {
				var writer *os.File
				f, writer, err = os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Close()
			} else {
				// procfs exposes a regular zero-sized file. This read-only descriptor
				// rejects write with EBADF and fsync with EINVAL without changing it.
				f, err = os.Open(tc.path)
				if err != nil {
					t.Fatal(err)
				}
			}
			defer f.Close()
			store.files["session"] = f
			err = store.appendJSONL("session", []byte("{}\n"))
			if err == nil || !strings.Contains(err.Error(), tc.operation) || !strings.Contains(err.Error(), "sync") {
				t.Fatalf("expected append and synchronization errors, got %v", err)
			}
			if store.files["session"] != f {
				t.Fatal("failed sync discarded the cached descriptor")
			}
			if _, err := f.Stat(); err != nil {
				t.Fatalf("descriptor cannot be retried: %v", err)
			}
			if release, err := store.LockTranscripts(t.Context()); err == nil {
				release()
				t.Fatal("restore crossed a failed sync")
			}
			if store.files["session"] != f {
				t.Fatal("failed restore barrier discarded the cached descriptor")
			}
			store.Flush()
			if !strings.Contains(log.String(), "sync") {
				t.Fatal("flush did not report failure")
			}
			log.Reset()
			store.Close()
			if !strings.Contains(log.String(), "sync") {
				t.Fatal("close did not report failure")
			}
			if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("shutdown left descriptor open: %v", err)
			}
		})
	}
}

func TestAppendTailFailurePreservesEarlierWrites(t *testing.T) {
	store := NewStore(t.TempDir(), slog.Default())
	defer store.Close()
	const session = "torn"
	if err := store.Append(t.Context(), session, Message{ID: "first", Role: RoleUser, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	f := store.files[session]
	if _, err := f.WriteString("{"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.basePath, "conversations", session+".jsonl")
	prior, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(t.Context(), session, Message{ID: "later", Role: RoleUser}); err == nil {
		t.Fatal("append accepted torn tail")
	}
	if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("original descriptor still open: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, prior) {
		t.Fatalf("failed append changed transcript: %v", err)
	}
	if err := os.Truncate(path, int64(len(prior)-1)); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(t.Context(), session, Message{ID: "later", Role: RoleUser}); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncSession(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ReadTranscriptForRecovery(t.Context(), session)
	if err != nil || len(rows) != 2 || rows[0].ID != "first" || rows[1].ID != "later" {
		t.Fatalf("recovered transcript: %+v, %v", rows, err)
	}
}
