package fileserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// watchedCrew watches the folder of one crew and keeps every event.
type watchedCrew struct {
	dir    string
	mu     sync.Mutex
	events []FileEvent
	hook   func(FileEvent)
}

func watchCrew(t *testing.T, maxDirs int, hook func(FileEvent)) *watchedCrew {
	t.Helper()
	base := t.TempDir()
	c := &watchedCrew{dir: filepath.Join(base, "crew"), hook: hook}
	w := NewWatcher(base, discardLogger(), func(_ string, ev FileEvent) {
		c.mu.Lock()
		c.events = append(c.events, ev)
		c.mu.Unlock()
		if c.hook != nil {
			c.hook(ev)
		}
	})
	if maxDirs > 0 {
		w.maxDirs = maxDirs
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); w.Close() })
	if err := w.Watch(ctx, "crew"); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *watchedCrew) count(event, path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, ev := range c.events {
		if ev.Event == event && ev.Path == filepath.FromSlash(path) {
			n++
		}
	}
	return n
}

func (c *watchedCrew) wait(t *testing.T, path string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); c.count("file_created", path) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			c.mu.Lock()
			defer c.mu.Unlock()
			t.Fatalf("%s was not reported; %s", path, describeEvents(c.events))
		}
	}
}

func (c *watchedCrew) mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(c.dir, filepath.FromSlash(path)), 0o750); err != nil {
		t.Fatal(err)
	}
}

func (c *watchedCrew) write(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, filepath.FromSlash(path)), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An agent makes a folder, also with folders in it, and writes into it at once.
func TestWatch_FilesInANewFolderAreReported(t *testing.T) {
	for _, folder := range []string{"agent", "agent/a", "agent/a/b/c"} {
		t.Run(folder, func(t *testing.T) {
			c := watchCrew(t, 0, nil)
			c.mkdir(t, folder)
			c.write(t, folder+"/first.txt")
			c.wait(t, folder+"/first.txt")
			c.write(t, folder+"/later.txt")
			c.wait(t, folder+"/later.txt")
		})
	}
}

// What the watch and the reading both see is reported once.
func TestWatch_NewFolderReportsEachFileOnce(t *testing.T) {
	c := watchCrew(t, 0, nil)
	var paths []string
	for i := range 30 {
		dir := fmt.Sprintf("agent/%d/deep/er", i)
		c.mkdir(t, dir)
		for j := range 8 {
			paths = append(paths, fmt.Sprintf("%s/%d.txt", dir, j))
			c.write(t, paths[len(paths)-1])
		}
	}
	for _, path := range paths {
		c.wait(t, path)
	}
	c.write(t, "last.txt")
	c.wait(t, "last.txt")
	for _, path := range append(paths, "agent", "agent/0", "agent/0/deep", "agent/0/deep/er") {
		if n := c.count("file_created", path); n != 1 {
			t.Errorf("%s was reported %d times, want once", path, n)
		}
	}
}

// A save that puts another file under a name just found is not the same news.
func TestWatch_ReplacingAFoundFileIsReported(t *testing.T) {
	c := watchCrew(t, 0, nil)
	c.mkdir(t, "agent/a")
	c.write(t, "agent/a/report.md")
	c.wait(t, "agent/a/report.md")
	c.write(t, "agent/a/report.tmp")
	if err := os.Rename(filepath.Join(c.dir, "agent/a/report.tmp"), filepath.Join(c.dir, "agent/a/report.md")); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); c.count("file_created", "agent/a/report.md")+c.count("file_modified", "agent/a/report.md")+c.count("file_deleted", "agent/a/report.md") < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the replaced file was not reported")
		}
	}
}

// A big tree that arrives at once does not hold back the events of other files.
func TestWatch_EventsGoBeforeABigNewTree(t *testing.T) {
	const dirs, files = 60, 20
	reading, wrote := make(chan struct{}), make(chan struct{})
	var once sync.Once
	c := watchCrew(t, 0, func(ev FileEvent) {
		if strings.HasPrefix(ev.Path, "node_modules"+string(filepath.Separator)) {
			once.Do(func() { close(reading); <-wrote })
			time.Sleep(100 * time.Microsecond)
		}
	})
	tree := filepath.Join(filepath.Dir(c.dir), "tree")
	for i := range dirs {
		dir := filepath.Join(tree, fmt.Sprint(i))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for j := range files {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(j)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Rename(tree, filepath.Join(c.dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reading:
	case <-time.After(10 * time.Second):
		t.Fatal("nothing in the new tree was reported")
	}
	c.write(t, "live.txt")
	close(wrote)
	c.wait(t, "live.txt")
	c.wait(t, fmt.Sprintf("node_modules/%d/%d", dirs-1, files-1))

	c.mu.Lock()
	defer c.mu.Unlock()
	before := 0
	for _, ev := range c.events {
		if ev.Path == "live.txt" {
			break
		}
		before++
	}
	if before > dirs*files/2 {
		t.Errorf("live.txt came after %d of %d entries of the new tree", before, dirs*files)
	}
}

// The limit is on folders watched now: one that is deleted makes room.
func TestWatch_LimitOfWatchedFolders(t *testing.T) {
	c := watchCrew(t, 3, nil) // the crew's own folder and two more
	for _, dir := range []string{"a", "b"} {
		c.mkdir(t, dir)
		c.write(t, dir+"/1.txt")
		c.wait(t, dir+"/1.txt")
	}
	c.mkdir(t, "c")
	c.wait(t, "c")
	c.write(t, "c/1.txt")
	c.write(t, "b/2.txt")
	c.wait(t, "b/2.txt")
	time.Sleep(100 * time.Millisecond)
	if c.count("file_created", "c/1.txt") != 0 {
		t.Error("a folder above the limit is watched")
	}
	if err := os.RemoveAll(filepath.Join(c.dir, "a")); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); c.count("file_deleted", "a") == 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	c.mkdir(t, "d")
	c.write(t, "d/1.txt")
	c.wait(t, "d/1.txt")
}

// A link inside a new folder is an entry. What it leads to is not read.
func TestWatch_LinkInANewFolderIsNotFollowed(t *testing.T) {
	c := watchCrew(t, 0, nil)
	other := filepath.Join(filepath.Dir(c.dir), "other-crew")
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "private.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.mkdir(t, "agent/a")
	if err := os.Symlink(other, filepath.Join(c.dir, "agent", "a", "link")); err != nil {
		t.Skip("no links here:", err)
	}
	c.wait(t, "agent/a/link")
	c.write(t, "agent/a/last.txt")
	c.wait(t, "agent/a/last.txt")
	if err := os.WriteFile(filepath.Join(other, "private2.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ev := range c.events {
		if strings.Contains(ev.Path, "private") {
			t.Errorf("reported a file of another crew: %+v", ev)
		}
	}
}
