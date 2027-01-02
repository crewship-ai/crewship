package localfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A save that breaks off, because the connection dropped or the disk filled
// up, leaves the file it was to replace as it was, and nothing beside it.
func TestWrite_FailedOverwriteKeepsTheFile(t *testing.T) {
	base := t.TempDir()
	p, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const key, original = "crew1/alex/report.md", "ORIGINAL CONTENT"
	if err := p.Write(ctx, key, strings.NewReader(original)); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("connection lost")
	err = p.Write(ctx, key, io.MultiReader(strings.NewReader("NEW"), failingReader{broken}))
	if !errors.Is(err, broken) {
		t.Fatalf("err = %v, want the read error", err)
	}
	dir := filepath.Join(base, "crew1", "alex")
	got, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Errorf("content = %q, want %q", got, original)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("%d entries beside the file, want only the file: %v", len(entries), entries)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }
