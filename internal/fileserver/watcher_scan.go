package fileserver

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// fsnotify reports what happens in a folder only from the moment the folder is
// watched, and it does not watch the folders inside. So a new folder is watched
// first and read second: what was there before the watch is found by reading, what
// comes later is reported by the watch, and what falls between is seen twice and
// reported once.

// maxWatchedDirs is how many folders one crew may have watched. The kernel gives
// each user a limited number of watches, and all crews share them.
const maxWatchedDirs = 8192

// foundSettle is how long a found entry waits for its own event after the last
// folder was read.
const foundSettle = 2 * time.Second

// readDirBatch keeps the memory small for a folder with very many entries.
const readDirBatch = 128

// crewWatch is the state of one crew's watch. Only the event loop uses it, apart
// from scan, which runs next to it.
type crewWatch struct {
	w      *Watcher
	fs     *fsnotify.Watcher
	crewID string
	dir    string
	root   *os.Root
	// Used by scan once the loop runs.
	watched int
	failed  bool // a folder could not be watched, and the log says so

	queue   []string               // new folders to read
	pending int                    // queued, or being read
	evented map[string]struct{}    // created while folders are being read
	found   map[string]fs.FileInfo // reported from reading, event not seen yet
}

// loop reports events until ctx ends. An event that is waiting always goes before
// an entry found by reading, so a big new tree does not delay the events.
func (c *crewWatch) loop(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	work, results, done := make(chan string), make(chan string), make(chan struct{})
	go func() {
		defer close(done)
		c.scan(ctx, work, results)
	}()
	defer func() { cancel(); <-done }()

	settle := time.NewTimer(foundSettle)
	defer settle.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-c.fs.Events:
			if !ok {
				return
			}
			c.event(event)
			continue
		default:
		}

		var out chan<- string
		var next string
		if len(c.queue) > 0 {
			out, next = work, c.queue[0]
		}
		select {
		case <-ctx.Done():
			return
		case event, ok := <-c.fs.Events:
			if !ok {
				return
			}
			c.event(event)
		case err, ok := <-c.fs.Errors:
			if !ok {
				return
			}
			c.w.logger.Warn("fsnotify error", "error", err)
		case out <- next:
			c.queue = c.queue[1:]
		case path := <-results:
			if path != "" { // empty: the folder has been read
				c.report(path)
				break
			}
			if c.pending--; c.pending == 0 {
				clear(c.evented)
				settle.Reset(foundSettle)
			}
		case <-settle.C:
			if c.pending == 0 {
				clear(c.found)
			}
		}
	}
}

func (c *crewWatch) event(event fsnotify.Event) {
	if event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
		delete(c.found, event.Name)
		delete(c.evented, event.Name)
	}
	if !event.Has(fsnotify.Create) {
		c.emit(event)
		return
	}
	// Lstat: a link to a folder is an entry of this crew, the folder it leads to
	// may not be.
	info, err := os.Lstat(event.Name)
	if before, ok := c.found[event.Name]; ok {
		delete(c.found, event.Name)
		// The same file, already reported. Another file under this name, such as
		// a save that replaces it, is news.
		if err == nil && os.SameFile(before, info) {
			return
		}
	}
	if c.pending > 0 {
		c.evented[event.Name] = struct{}{}
	}
	c.emit(event)
	if err == nil && info.IsDir() {
		c.read(event.Name)
	}
}

// report handles an entry that reading a new folder found.
func (c *crewWatch) report(path string) {
	if _, ok := c.evented[path]; ok {
		return
	}
	if _, ok := c.found[path]; ok {
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		return // gone again
	}
	c.found[path] = info
	c.emit(fsnotify.Event{Name: path, Op: fsnotify.Create})
	if info.IsDir() {
		c.read(path)
	}
}

func (c *crewWatch) read(dir string) {
	c.queue = append(c.queue, dir)
	c.pending++
}

func (c *crewWatch) emit(event fsnotify.Event) {
	if fe := c.w.toFileEvent(event, c.dir); fe != nil && c.w.handler != nil {
		c.w.handler(c.crewID, *fe)
	}
}

// scan watches and reads the folders it is given, one at a time.
func (c *crewWatch) scan(ctx context.Context, work <-chan string, results chan<- string) {
	full := false
	send := func(path string) bool {
		select {
		case results <- path:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		var dir string
		select {
		case dir = <-work:
		case <-ctx.Done():
			return
		}
		if c.watched >= c.w.maxDirs {
			// Folders that were deleted no longer count.
			c.watched = len(c.fs.WatchList())
		}
		if c.watched < c.w.maxDirs {
			c.scanDir(dir, send)
		} else if !full {
			full = true
			c.w.logger.Warn("too many folders to watch, new ones are not reported live", "crew_id", c.crewID, "limit", c.w.maxDirs)
		}
		if !send("") {
			return
		}
	}
}

// scanDir opens the folder below the crew's own, and only if it is still the
// folder it was: an agent can put a link in its place at any time.
func (c *crewWatch) scanDir(dir string, send func(string) bool) {
	rel, err := filepath.Rel(c.dir, dir)
	if err != nil {
		return
	}
	before, err := c.root.Lstat(rel)
	if err != nil || !before.IsDir() {
		return
	}
	if err := c.fs.Add(dir); err != nil {
		if !c.failed {
			c.failed = true
			c.w.logger.Warn("cannot watch a new folder, more may follow", "crew_id", c.crewID, "path", rel, "error", err)
		}
		return
	}
	c.watched++
	f, err := c.root.Open(rel)
	if err == nil {
		defer f.Close()
		var now fs.FileInfo
		if now, err = f.Stat(); err == nil && !os.SameFile(before, now) {
			err = fs.ErrNotExist
		}
	}
	if err != nil {
		_ = c.fs.Remove(dir)
		return
	}
	for {
		entries, err := f.ReadDir(readDirBatch)
		for _, entry := range entries {
			if !send(filepath.Join(dir, entry.Name())) {
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				c.w.logger.Warn("cannot read a new folder", "crew_id", c.crewID, "path", rel, "error", err)
			}
			return
		}
	}
}
