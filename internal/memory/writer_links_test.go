package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// WriteFile works in the directory it opened, whatever the path names later.
func TestWriteFileStaysInsideTheCrewDirectory(t *testing.T) {
	setup := func(t *testing.T) (daily, outside string) {
		mem := filepath.Join(t.TempDir(), "crews", "c1", "agents", "a1", ".memory")
		if err := os.MkdirAll(mem, 0o755); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(mem, "daily"), t.TempDir()
	}
	refused := func(t *testing.T, err error, outside string) {
		t.Helper()
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("%d file(s) landed outside the crew directory", len(entries))
		}
		if err == nil {
			t.Error("a write that left the crew directory reported success")
		}
	}

	t.Run("a link that was already there", func(t *testing.T) {
		daily, outside := setup(t)
		if err := os.Symlink(outside, daily); err != nil {
			t.Fatal(err)
		}
		_, err := WriteFile(context.Background(), filepath.Join(daily, "note.md"), []byte("note"), WriteConfig{})
		refused(t, err, outside)
	})

	t.Run("a link swapped in after the lock", func(t *testing.T) {
		daily, outside := setup(t)
		// The second look at the context comes right after the lock was taken.
		ctx := &swapContext{Context: context.Background(), at: 2, swap: func() {
			if err := os.Rename(daily, daily+".real"); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(outside, daily); err != nil {
				t.Error(err)
			}
		}}
		_, err := WriteFile(ctx, filepath.Join(daily, "note.md"), []byte("note"), WriteConfig{})
		if ctx.looks < ctx.at {
			t.Fatalf("the context was read %d times, the swap never ran", ctx.looks)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("%d file(s) landed outside the crew directory", len(entries))
		}
		// The write belongs to the directory it locked, wherever that is now.
		if got, readErr := os.ReadFile(filepath.Join(daily+".real", "note.md")); err != nil || readErr != nil || string(got) != "note" {
			t.Errorf("the locked directory holds %q (write %v, read %v)", got, err, readErr)
		}
	})

	t.Run("the first write of a new crew still works", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "crews", "c1", "shared", ".memory", "daily", "note.md")
		if _, err := WriteFile(context.Background(), path, []byte("note"), WriteConfig{}); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "note" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}

// swapContext runs swap when the writer asks for its error the at-th time.
type swapContext struct {
	context.Context
	at, looks int
	swap      func()
}

func (c *swapContext) Err() error {
	if c.looks++; c.looks == c.at {
		c.swap()
	}
	return c.Context.Err()
}
