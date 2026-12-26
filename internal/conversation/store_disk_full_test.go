package conversation

import (
	"errors"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
)

// A disk that fills up in the middle of a write leaves part of a record. The
// chat must take the next message as soon as there is room again.
func TestAppendAfterDiskFull(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		name := "same process"
		if reopen {
			name = "after a restart"
		}
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			store := NewStore(base, slog.Default())
			defer func() { store.Close() }()
			const session = "full"
			if err := store.Append(t.Context(), session, Message{ID: "first", Role: RoleUser, Content: "keep"}); err != nil {
				t.Fatal(err)
			}
			store.write = func(f *os.File, data []byte) (int, error) {
				n, err := f.Write(data[:len(data)/2])
				return n, errors.Join(err, syscall.ENOSPC)
			}
			if err := store.Append(t.Context(), session, Message{ID: "refused", Role: RoleUser, Content: strings.Repeat("x", 100)}); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("append on a full disk: %v", err)
			}

			store.write = (*os.File).Write
			if reopen {
				store.Close()
				store = NewStore(base, slog.Default())
			}
			if err := store.Append(t.Context(), session, Message{ID: "second", Role: RoleUser, Content: "after"}); err != nil {
				t.Fatalf("the chat takes no message after the disk was full: %v", err)
			}
			rows, err := store.ReadTranscriptForRecovery(t.Context(), session)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 || rows[0].ID != "first" || rows[1].ID != "second" {
				t.Fatalf("transcript = %+v", rows)
			}
		})
	}
}
