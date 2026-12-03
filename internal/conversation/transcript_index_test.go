package conversation

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func indexedBytes(s *Store) int64 {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	return s.indexStats.bytesRead
}

func appendN(t testing.TB, s *Store, session string, from, n int) {
	t.Helper()
	for i := from; i < from+n; i++ {
		role := RoleUser
		if i%2 == 1 {
			role = RoleAssistant
		}
		if err := s.Append(context.Background(), session, Message{ID: fmt.Sprintf("m%03d", i), Role: role, Content: strings.Repeat("x", 200), Timestamp: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
}

// Review of #5732, finding 2: a chat read does one pass over its transcript.
// The supersede rows and the revision come from an index that reads only
// what was appended since the last read.
func TestTranscriptIndex_ReadsOnlyAppendedBytes(t *testing.T) {
	s := NewStore(t.TempDir(), slog.Default())
	ctx := context.Background()
	const chat = "chat-index"
	appendN(t, s, chat, 0, 20)
	path := filepath.Join(s.basePath, "conversations", chat+".jsonl")
	info, _ := os.Stat(path)

	view, err := s.ReadTranscriptView(ctx, chat, false)
	if err != nil || view.Revision != 20 || len(view.Messages) != 20 {
		t.Fatalf("view = %d messages, revision %d, %v", len(view.Messages), view.Revision, err)
	}
	if got := indexedBytes(s); got != info.Size() {
		t.Fatalf("first read indexes the file once: %d of %d bytes", got, info.Size())
	}
	for i := 0; i < 3; i++ {
		if _, err := s.ReadTranscriptView(ctx, chat, false); err != nil {
			t.Fatal(err)
		}
		if rev, err := s.Revision(ctx, chat); err != nil || rev != 20 {
			t.Fatalf("revision = %d, %v", rev, err)
		}
	}
	if got := indexedBytes(s); got != info.Size() {
		t.Fatalf("unchanged transcript re-read by the index: %d bytes", got)
	}

	appendN(t, s, chat, 20, 1)
	grown, _ := os.Stat(path)
	if rev, err := s.Revision(ctx, chat); err != nil || rev != 21 {
		t.Fatalf("revision after append = %d, %v", rev, err)
	}
	if got := indexedBytes(s); got != grown.Size() {
		t.Fatalf("after one append the index read %d bytes, want only the new row (total %d)", got, grown.Size())
	}

	// A supersede row appended later still hides the replaced message.
	if _, err := s.Supersede(ctx, chat, SupersedeRecord{MessageIDs: []string{"m020"}, Reason: "answer_again", ByRunID: "run-2"}); err != nil {
		t.Fatal(err)
	}
	view, err = s.ReadTranscriptView(ctx, chat, false)
	if err != nil || view.Revision != 22 || len(view.Messages) != 20 {
		t.Fatalf("after supersede: %d messages, revision %d, %v", len(view.Messages), view.Revision, err)
	}
	versions, _ := s.ReadTranscriptView(ctx, chat, true)
	if last := versions.Messages[len(versions.Messages)-1]; last.ID != "m020" || last.Superseded == nil || last.Superseded.ByRunID != "run-2" {
		t.Fatalf("versions view tail = %+v", last)
	}
}

// A transcript replaced (a restore) or rewritten in place is indexed again
// from its start.
func TestTranscriptIndex_RewrittenFileIsReadAgain(t *testing.T) {
	s := NewStore(t.TempDir(), slog.Default())
	ctx := context.Background()
	const chat = "chat-rewrite"
	appendN(t, s, chat, 0, 4)
	if rev, _ := s.Revision(ctx, chat); rev != 4 {
		t.Fatalf("revision = %d", rev)
	}
	path := filepath.Join(s.basePath, "conversations", chat+".jsonl")
	data, _ := os.ReadFile(path)
	lines := strings.SplitAfter(string(data), "\n")

	// Same inode, rewritten longer: two rows, then a supersede of m000, then more rows.
	sup := `{"id":"sup_x","session_id":"chat-rewrite","role":"","content":"","ts":"2026-12-02T00:00:00Z","record":"supersede","supersede":{"message_ids":["m000"],"reason":"edit","by_run_id":"r"}}` + "\n"
	rewritten := lines[0] + lines[1] + sup + lines[2] + lines[3] + lines[2]
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(rewritten); err != nil {
		t.Fatal(err)
	}
	f.Close()
	view, err := s.ReadTranscriptView(ctx, chat, false)
	if err != nil || view.Revision != 6 {
		t.Fatalf("rewritten view revision = %d, %v", view.Revision, err)
	}
	for _, m := range view.Messages {
		if m.ID == "m000" {
			t.Fatal("the rewritten file's supersede row was missed")
		}
	}

	// Replaced by a shorter file.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(lines[0]), 0o600); err != nil {
		t.Fatal(err)
	}
	if rev, err := s.Revision(ctx, chat); err != nil || rev != 1 {
		t.Fatalf("replaced file revision = %d, %v", rev, err)
	}
}

// A row still being written counts toward the revision but is not cached.
func TestTranscriptIndex_PartialRowIsNotCached(t *testing.T) {
	s := NewStore(t.TempDir(), slog.Default())
	ctx := context.Background()
	const chat = "chat-partial"
	appendN(t, s, chat, 0, 2)
	path := filepath.Join(s.basePath, "conversations", chat+".jsonl")
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	_, _ = f.WriteString(`{"id":"m-half","role":"user"`)
	if rev, _ := s.Revision(ctx, chat); rev != 3 {
		t.Fatalf("revision with a partial row = %d", rev)
	}
	_, _ = f.WriteString(`,"content":"done","ts":"2026-12-02T00:00:00Z"}` + "\n")
	f.Close()
	if rev, _ := s.Revision(ctx, chat); rev != 3 {
		t.Fatalf("revision once the row is complete = %d", rev)
	}
	appendN(t, s, chat, 2, 1)
	if rev, _ := s.Revision(ctx, chat); rev != 4 {
		t.Fatalf("revision = %d", rev)
	}
}

func BenchmarkRevisionLongChat(b *testing.B) {
	s := NewStore(b.TempDir(), slog.Default())
	appendN(b, s, "bench", 0, 2000)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Revision(ctx, "bench"); err != nil {
			b.Fatal(err)
		}
	}
}
