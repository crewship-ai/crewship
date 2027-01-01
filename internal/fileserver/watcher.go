package fileserver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// FileEvent represents a filesystem change in a crew's output directory.
type FileEvent struct {
	Event     string    `json:"event"`
	Path      string    `json:"path"`
	Agent     string    `json:"agent"`
	Size      int64     `json:"size"`
	Timestamp time.Time `json:"timestamp"`
}

// EventHandler is called when a filesystem change is detected in a watched directory.
type EventHandler func(crewID string, event FileEvent)

// Watcher monitors crew output directories for file changes and invokes
// the handler callback on each event.
type Watcher struct {
	basePath string
	logger   *slog.Logger
	handler  EventHandler
	maxDirs  int // folders watched per crew

	// mu guards closed and every watches.Add. A sync.WaitGroup panics with
	// "reused before previous Wait has returned" if an Add lands while a Wait
	// is in flight, and Watch is reachable from HTTP handlers that can fire
	// during shutdown — so the two must be mutually exclusive, not merely
	// unlikely to overlap.
	mu      sync.Mutex
	closed  bool
	watches sync.WaitGroup
}

// ErrWatcherClosed is returned by Watch once Close has begun. Close is
// terminal: a Watcher that has been closed does not accept new watches.
var ErrWatcherClosed = errors.New("fileserver: watcher closed")

// closeTimeout bounds Close so a handler wedged on a full channel cannot hang
// shutdown forever; the descriptors leak until process exit in that case, which
// is strictly better than never returning.
const closeTimeout = 5 * time.Second

// NewWatcher creates a Watcher that monitors directories under basePath.
func NewWatcher(basePath string, logger *slog.Logger, handler EventHandler) *Watcher {
	return &Watcher{
		basePath: basePath,
		logger:   logger,
		handler:  handler,
		maxDirs:  maxWatchedDirs,
	}
}

// Close blocks until every goroutine started by Watch has observed its context
// cancellation and released the underlying fsnotify watcher. Cancel the Watch
// contexts first, or Close waits out closeTimeout for nothing.
//
// Waiting is the point: callers tear the watched directories down right after
// shutdown, and on the kqueue backends (macOS, *BSD) fsnotify holds one
// descriptor per watched file and closes them all inside Watcher.Close. If a
// flood of NOTE_DELETE arrives while that is running, fsnotify v1.10.1 can
// close the same descriptor twice (its readEvents→remove path drops the
// watches lock between the map lookup and the unix.Close that Close is doing
// concurrently). The second close lands on whatever descriptor the process has
// since opened for that number — in CI that was the directory fd of an
// unrelated parallel test's os.RemoveAll, which then failed with EBADF. See
// #1286.
//
// Close is terminal and idempotent: after it, Watch returns ErrWatcherClosed,
// and calling Close again just drains again.
func (w *Watcher) Close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		w.watches.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(closeTimeout):
		w.logger.Warn("file watcher shutdown timed out", "timeout", closeTimeout)
	}
}

// Watch starts watching the output directory for a crew, invoking the handler
// on file changes. The watcher runs until ctx is cancelled.
func (w *Watcher) Watch(ctx context.Context, crewID string) error {
	if crewID == "" || filepath.IsAbs(crewID) || strings.Contains(crewID, "..") {
		return fmt.Errorf("invalid crew ID: %q", crewID)
	}

	outputDir := filepath.Join(w.basePath, filepath.Clean(crewID))
	if err := os.MkdirAll(outputDir, 0750); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("new fsnotify watcher: %w", err)
	}

	root, err := os.OpenRoot(outputDir)
	if err != nil {
		watcher.Close()
		return fmt.Errorf("open output dir: %w", err)
	}
	watched, err := addAllDirs(watcher, outputDir, w.maxDirs)
	if err != nil {
		root.Close()
		watcher.Close()
		return fmt.Errorf("watch output dir: %w", err)
	}
	if watched >= w.maxDirs {
		w.logger.Warn("too many folders to watch, some are not reported live", "crew_id", crewID, "limit", w.maxDirs)
	}

	// Register under the lock so the Add cannot race Close's Wait.
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		root.Close()
		watcher.Close()
		return ErrWatcherClosed
	}
	w.watches.Add(1)
	w.mu.Unlock()

	go func() {
		// Done last: Close must not release until the descriptors are actually
		// gone, so watcher.Close has to run first.
		defer w.watches.Done()
		defer watcher.Close()
		defer root.Close()
		c := &crewWatch{
			w: w, fs: watcher, crewID: crewID, dir: outputDir, root: root, watched: watched,
			evented: map[string]struct{}{}, found: map[string]fs.FileInfo{},
		}
		c.loop(ctx)
	}()

	w.logger.Info("watching output directory", "crew_id", crewID, "path", outputDir)
	return nil
}

func (w *Watcher) toFileEvent(event fsnotify.Event, baseDir string) *FileEvent {
	rel, err := filepath.Rel(baseDir, event.Name)
	if err != nil {
		return nil
	}

	var opStr string
	switch {
	case event.Has(fsnotify.Create):
		opStr = "file_created"
	case event.Has(fsnotify.Write):
		opStr = "file_modified"
	case event.Has(fsnotify.Remove):
		opStr = "file_deleted"
	case event.Has(fsnotify.Rename):
		opStr = "file_deleted"
	default:
		return nil
	}

	var size int64
	if info, err := os.Lstat(event.Name); err == nil {
		size = info.Size()
	}

	return &FileEvent{
		Event:     opStr,
		Path:      rel,
		Agent:     extractAgentSlug(rel),
		Size:      size,
		Timestamp: time.Now().UTC(),
	}
}

func extractAgentSlug(relPath string) string {
	parts := strings.SplitN(relPath, string(filepath.Separator), 2)
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

// addAllDirs watches dir and the folders in it, limit at most, and returns how
// many.
func addAllDirs(w *fsnotify.Watcher, dir string, limit int) (int, error) {
	n := 0
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if n >= limit {
			return filepath.SkipAll
		}
		if err := w.Add(path); err != nil {
			return err
		}
		n++
		return nil
	})
	return n, err
}
