package conversation

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

const tornChat = "torn"

func transcriptFiles(t *testing.T, base string) (transcript, aside []byte) {
	t.Helper()
	path := filepath.Join(base, "conversations", tornChat+".jsonl")
	transcript, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	aside, err = os.ReadFile(path + incompleteSuffix)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return transcript, aside
}

func messageIDs(rows []Message) string {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	return strings.Join(ids, ",")
}

func tornStore(t *testing.T, base string) (*Store, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	store := NewStore(base, slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(store.Close)
	return store, &logs
}

// The process can be killed after any byte of the last record. Whatever is
// left, the chat takes the next message after a restart, no earlier message
// changes, and what was cut short is kept beside the transcript.
func TestAppendAfterCrashAtEveryByte(t *testing.T) {
	seed, _ := tornStore(t, t.TempDir())
	for _, msg := range []Message{
		{ID: "first", Role: RoleUser, Content: "keep"},
		{ID: "last", Role: RoleAssistant, Content: "Žluťoučký \"kůň\" {}\n[1]", Parts: []Part{{Type: "text", Content: "část"}}},
	} {
		if err := seed.Append(t.Context(), tornChat, msg); err != nil {
			t.Fatal(err)
		}
	}
	full, _ := transcriptFiles(t, seed.basePath)
	begin := bytes.IndexByte(full, '\n') + 1

	for cut := begin; cut <= len(full); cut++ {
		for _, first := range []string{"write", "recovery read"} {
			base := t.TempDir()
			path := filepath.Join(base, "conversations", tornChat+".jsonl")
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, full[:cut], 0o600); err != nil {
				t.Fatal(err)
			}
			whole := cut >= len(full)-1 // only the line end is missing, or nothing
			want, wantAside := "first", ""
			if whole {
				want = "first,last"
			} else if cut > begin {
				wantAside = string(full[begin:cut]) + "\n"
			}

			store, logs := tornStore(t, base)
			if first == "recovery read" {
				rows, err := store.ReadTranscriptForRecovery(t.Context(), tornChat)
				if err != nil || messageIDs(rows) != want {
					t.Fatalf("cut %d: recovery read = %s, %v; want %s", cut, messageIDs(rows), err, want)
				}
			}
			if err := store.Append(t.Context(), tornChat, Message{ID: "next", Role: RoleUser, Content: "after"}); err != nil {
				t.Fatalf("cut %d, %s first: the chat takes no message after a crash: %v", cut, first, err)
			}
			rows, err := store.ReadTranscriptForRecovery(t.Context(), tornChat)
			if err != nil || messageIDs(rows) != want+",next" {
				t.Fatalf("cut %d: transcript = %s, %v; want %s,next", cut, messageIDs(rows), err, want)
			}
			transcript, aside := transcriptFiles(t, base)
			if !bytes.HasPrefix(transcript, full[:begin]) || string(aside) != wantAside {
				t.Fatalf("cut %d: earlier rows changed or fragment lost: aside %q, want %q", cut, aside, wantAside)
			}
			if touched := cut > begin && cut < len(full); touched != (logs.Len() > 0) {
				t.Fatalf("cut %d: log = %q", cut, logs)
			}
			if strings.Contains(logs.String(), "ůň") {
				t.Fatalf("cut %d: the log holds what was said", cut)
			}
			store.Close()

			// A second start finds nothing to do.
			again, logs := tornStore(t, base)
			if _, err := again.ReadTranscriptForRecovery(t.Context(), tornChat); err != nil {
				t.Fatal(err)
			}
			again.mu.Lock()
			root, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal(err)
			}
			f, err := root.OpenFile("conversations/"+tornChat+".jsonl", os.O_APPEND|os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			err = errors.Join(again.settleTail(root, tornChat, f), f.Close(), root.Close())
			again.mu.Unlock()
			after, asideAfter := transcriptFiles(t, base)
			if err != nil || !bytes.Equal(after, transcript) || !bytes.Equal(asideAfter, aside) || logs.Len() > 0 {
				t.Fatalf("cut %d: the second start changed something: %v %q", cut, err, logs)
			}
		}
	}
}

func writeTorn(t *testing.T, base, content string) string {
	t.Helper()
	path := filepath.Join(base, "conversations", tornChat+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const tornFirst = `{"id":"first","session_id":"torn","role":"user","content":"keep","ts":"2026-01-01T00:00:00Z"}` + "\n"

// Damage in the middle is not this repair's business, and neither is a last
// line that has its end.
func TestOpeningLeavesTheMiddleAlone(t *testing.T) {
	base := t.TempDir()
	content := tornFirst + "{broken\n" + tornFirst + "{also broken\n"
	writeTorn(t, base, content)
	store, logs := tornStore(t, base)
	if err := store.Append(t.Context(), tornChat, Message{ID: "next", Role: RoleUser, Content: "x"}); err != nil {
		t.Fatal(err)
	}
	transcript, aside := transcriptFiles(t, base)
	if !strings.HasPrefix(string(transcript), content) || aside != nil || logs.Len() > 0 {
		t.Fatalf("transcript = %q, aside = %q, log = %q", transcript, aside, logs)
	}
}

// A crash after the fragment was set aside and before the transcript was
// shortened must not keep it twice; a different one is added to it.
func TestIncompleteRecordIsKeptOnce(t *testing.T) {
	base := t.TempDir()
	path := writeTorn(t, base, tornFirst+`{"id":"cut`)
	if err := os.WriteFile(path+incompleteSuffix, []byte(`{"id":"cut`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"{\"id\":\"cut\n", "{\"id\":\"cut\n{\"id\":\"other\n"} {
		store, _ := tornStore(t, base)
		if _, err := store.ReadTranscriptForRecovery(t.Context(), tornChat); err != nil {
			t.Fatal(err)
		}
		transcript, aside := transcriptFiles(t, base)
		if string(transcript) != tornFirst || string(aside) != want {
			t.Fatalf("transcript = %q, aside = %q, want %q", transcript, aside, want)
		}
		writeTorn(t, base, tornFirst+`{"id":"other`)
	}
}

// If the fragment cannot be kept, the transcript stays as it is.
func TestIncompleteRecordIsNotDroppedWhenItCannotBeKept(t *testing.T) {
	base := t.TempDir()
	torn := tornFirst + `{"id":"cut`
	path := writeTorn(t, base, torn)
	if err := os.Mkdir(path+incompleteSuffix, 0o750); err != nil {
		t.Fatal(err)
	}
	store, _ := tornStore(t, base)
	if err := store.Append(t.Context(), tornChat, Message{ID: "next", Role: RoleUser, Content: "x"}); err == nil {
		t.Fatal("appended although the fragment could not be kept")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != torn {
		t.Fatalf("transcript = %q, %v", got, err)
	}
}

// The disk filled up and the fragment could not be taken back either. The
// message was reported as not saved, so it stays out even if all its bytes
// were written; the chat goes on without a restart.
func TestAppendAfterFailedTruncate(t *testing.T) {
	for _, missing := range []int{0, 1, 30} {
		base := t.TempDir()
		store, _ := tornStore(t, base)
		if err := store.Append(t.Context(), tornChat, Message{ID: "first", Role: RoleUser, Content: "keep"}); err != nil {
			t.Fatal(err)
		}
		store.write = func(f *os.File, data []byte) (int, error) {
			n, err := f.Write(data[:len(data)-missing])
			return n, errors.Join(err, syscall.EIO)
		}
		store.truncate = func(*os.File, int64) error { return syscall.EIO }
		if err := store.Append(t.Context(), tornChat, Message{ID: "refused", Role: RoleUser, Content: "not saved"}); !errors.Is(err, syscall.EIO) {
			t.Fatal(err)
		}
		store.write, store.truncate = (*os.File).Write, (*os.File).Truncate
		if err := store.Append(t.Context(), tornChat, Message{ID: "second", Role: RoleUser, Content: "after"}); err != nil {
			t.Fatalf("missing %d: the chat takes no message: %v", missing, err)
		}
		rows, err := store.ReadTranscriptForRecovery(t.Context(), tornChat)
		if err != nil || messageIDs(rows) != "first,second" {
			t.Fatalf("missing %d: transcript = %s, %v", missing, messageIDs(rows), err)
		}
		if _, aside := transcriptFiles(t, base); !bytes.Contains(aside, []byte(`"refused"`)) {
			t.Fatalf("missing %d: the record left no trace: %q", missing, aside)
		}
	}
}

// The part set aside holds what was said, so only the server's own account may
// read it, also when an earlier version left the file open to its group.
func TestIncompleteRecordIsPrivate(t *testing.T) {
	for _, before := range []os.FileMode{0, 0o644} {
		base := t.TempDir()
		path := filepath.Join(base, "conversations", tornChat+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"id":"cut`), 0o600); err != nil {
			t.Fatal(err)
		}
		if before != 0 {
			if err := os.WriteFile(path+incompleteSuffix, []byte("earlier\n"), before); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path+incompleteSuffix, before); err != nil {
				t.Fatal(err)
			}
		}
		store, _ := tornStore(t, base)
		if err := store.Append(t.Context(), tornChat, Message{ID: "next", Role: RoleUser, Content: "after"}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path + incompleteSuffix)
		if err != nil {
			t.Fatal(err)
		}
		// Windows has no such modes.
		if got := info.Mode().Perm(); got != 0o600 && runtime.GOOS != "windows" {
			t.Fatalf("mode before %o: the part set aside has mode %o, want 600", before, got)
		}
	}
}
