//go:build !windows

package fileserver

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A folder link an agent leaves in its output folder is reported as an entry,
// but what happens behind it belongs to someone else.
func TestWatcherDoesNotFollowALinkOutOfTheCrew(t *testing.T) {
	base := t.TempDir()
	other := filepath.Join(base, "other-crew", "bob")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	events := make(chan FileEvent, 64)
	w := NewWatcher(base, slog.Default(), func(_ string, ev FileEvent) { events <- ev })
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); w.Close() }()
	if err := w.Watch(ctx, "crew"); err != nil {
		t.Fatal(err)
	}
	waitFor := func(path string) []FileEvent {
		var seen []FileEvent
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-events:
				seen = append(seen, ev)
				if ev.Path == path {
					return seen
				}
			case <-deadline:
				t.Fatalf("no event for %s; saw %+v", path, seen)
			}
		}
	}
	if err := os.Symlink(other, filepath.Join(base, "crew", "link")); err != nil {
		t.Fatal(err)
	}
	waitFor("link")
	// The second event proves the handler has finished with the first one.
	if err := os.WriteFile(filepath.Join(base, "crew", "first.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor("first.txt")
	if err := os.WriteFile(filepath.Join(other, "private.txt"), []byte("private"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(base, "crew", "last.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, ev := range waitFor("last.txt") {
		if strings.Contains(ev.Path, "private.txt") {
			t.Errorf("reported a file of another crew: %+v", ev)
		}
	}
}
