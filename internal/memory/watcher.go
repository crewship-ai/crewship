package memory

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// WatchConfig parameterises the memory directory watcher. The
// debounce window coalesces bursts of writes from the consolidator
// or the agent's editor into a single reindex pass; the poll
// interval is the cross-host fallback for environments where
// fsnotify is unreliable (Docker Desktop bind-mounts on macOS /
// Windows, WSL2 9p mounts).
//
// Killswitch: callers honouring CREWSHIP_MEMORY_WATCHER=0 should set
// UseFsnotify=false AND PollInterval=0 to disable the watcher
// entirely.
type WatchConfig struct {
	// Debounce is the no-activity window after which the accumulated
	// set of changed paths is emitted as one event. Defaults to 1.5s.
	Debounce time.Duration
	// PollInterval is the mtime-poll cadence. 0 disables polling
	// (rely on fsnotify only). Defaults to 30s.
	PollInterval time.Duration
	// UseFsnotify toggles the kernel-level watcher. Defaults to true.
	// Set false on Docker Desktop bind-mounts or WSL where events
	// may not arrive.
	UseFsnotify bool
	// EmitInitialSnapshot reports existing paths from the first poll snapshot.
	// Opt-in for an audit root observed absent at boot; ordinary watchers and
	// existing-root restarts retain the silent historical baseline. No extra walk.
	EmitInitialSnapshot bool

	// Logger receives warn/error lines. nil → slog.Default.
	Logger *slog.Logger

	// hooks is a test seam over the fsnotify calls that can fail on a
	// real host (inotify instance or watch limits, permission errors).
	// Zero value uses the real fsnotify implementation.
	hooks fsnotifyHooks
}

// fsnotifyHooks lets tests inject fsnotify failures without global
// state, so a leftover watcher goroutine from another test can never
// observe a swapped function.
type fsnotifyHooks struct {
	// afterPollSnapshot observes actual completed scans in owned fixtures only.
	// Nil in production; per-watcher state avoids global hook races.
	afterPollSnapshot func()
	newWatcher        func() (*fsnotify.Watcher, error)
	add               func(fw *fsnotify.Watcher, path string) error
}

func (h fsnotifyHooks) newFsnotify() (*fsnotify.Watcher, error) {
	if h.newWatcher != nil {
		return h.newWatcher()
	}
	return fsnotify.NewWatcher()
}

func (h fsnotifyHooks) addWatch(fw *fsnotify.Watcher, path string) error {
	if h.add != nil {
		return h.add(fw, path)
	}
	return fw.Add(path)
}

// WatchEvent carries the deduped set of paths that changed in a
// debounce window. Reindexers can treat it as "something under root
// moved; rebuild your view" without per-path branching.
type WatchEvent struct {
	Paths []string
	TS    time.Time
}

// Watcher is the running watcher state. Construct via StartWatcher.
type Watcher struct {
	cfg       WatchConfig
	root      string
	ctx       context.Context
	events    chan WatchEvent
	stop      chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
	// flushWG tracks in-flight flush() calls spawned by time.AfterFunc
	// so Stop() can wait for them before closing w.events. Without
	// this, a flush firing concurrently with Stop could send on a
	// closed channel and panic the watcher goroutine.
	flushWG sync.WaitGroup

	// debounceMu guards pendingPaths + debounceTimer. The dispatcher
	// goroutine batches incoming raw events into pendingPaths until
	// the debounce timer fires.
	debounceMu     sync.Mutex
	pendingPaths   map[string]struct{}
	debounceTimer  *time.Timer
	debounceActive bool
	// stopped is set by Stop under debounceMu. A flush that sees it returns
	// before joining flushWG, and note no longer arms the timer, so Stop's
	// flushWG.Wait covers every callback that can still send (#4814).
	stopped bool
}

// StartWatcher launches a memory-directory watcher rooted at `root`.
// Returns immediately; events arrive on Events(). Stop() must be
// called to release resources.
//
// Returns an error if `root` does not exist. When UseFsnotify is true
// and fsnotify cannot start (or cannot watch root), the watcher logs a
// warning and continues with the poll fallback when PollInterval > 0;
// only an fsnotify-only watcher (PollInterval == 0) returns the error,
// because nothing would be watching. The poll-only mode does
// not require root to exist at construction — but the symmetry with
// fsnotify (which does) keeps callers honest about provisioning the
// directory upfront.
func StartWatcher(ctx context.Context, root string, cfg WatchConfig) (*Watcher, error) {
	if cfg.Debounce <= 0 {
		cfg.Debounce = 1500 * time.Millisecond
	}
	if cfg.PollInterval < 0 {
		cfg.PollInterval = 0
	} else if cfg.PollInterval == 0 && !cfg.UseFsnotify {
		// At least one detection mechanism must be active.
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	st, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat watch root: %w", err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("watch root %q is not a directory", root)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	w := &Watcher{
		cfg:          cfg,
		root:         root,
		ctx:          ctx,
		events:       make(chan WatchEvent, 4),
		stop:         make(chan struct{}),
		pendingPaths: make(map[string]struct{}),
	}

	if cfg.UseFsnotify {
		fw, err := startFsnotify(root, cfg)
		switch {
		case err == nil:
			w.wg.Add(1)
			go w.runFsnotify(fw)
		case cfg.PollInterval > 0:
			// fsnotify is the fast path, not the only one: inotify
			// instance or watch limits must not take the poll
			// fallback down with them.
			cfg.Logger.Warn("memory watcher: fsnotify unavailable, continuing with poll fallback only",
				"root", root, "poll_interval", cfg.PollInterval, "error", err)
		default:
			// Polling explicitly disabled: nothing would watch root.
			return nil, err
		}
	}

	if cfg.PollInterval > 0 {
		w.wg.Add(1)
		go w.runPoll()
	}

	return w, nil
}

// startFsnotify creates the kernel watcher and registers root plus
// every existing subdirectory. Creation and root-watch failures are returned.
// Subdirectory failures are tolerated only when polling covers them;
// otherwise the partial watcher is closed and the error is returned.
func startFsnotify(root string, cfg WatchConfig) (*fsnotify.Watcher, error) {
	fw, err := cfg.hooks.newFsnotify()
	if err != nil {
		return nil, fmt.Errorf("fsnotify.NewWatcher: %w", err)
	}
	if err := addRecursiveWatch(fw, root, cfg.hooks, cfg.Logger, cfg.PollInterval > 0); err != nil {
		_ = fw.Close()
		return nil, fmt.Errorf("add recursive watch: %w", err)
	}
	return fw, nil
}

// Events returns the channel events are emitted on. The channel is
// closed by Stop.
func (w *Watcher) Events() <-chan WatchEvent {
	return w.events
}

// Stop drains the goroutines and closes the event channel. Idempotent.
//
// Shutdown order matters: (a) signal stop so producer goroutines bail,
// (b) under debounceMu, mark the watcher stopped and cancel any pending
// debounce timer, so no later flush joins flushWG and no note re-arms the
// timer, then (c) wait for the flushes that joined before (b). Only after
// that is it safe to close(w.events). time.AfterFunc callbacks are not
// tracked in wg; joining flushWG outside the lock let a late callback join
// after the Wait and send on the closed channel (#4814).
func (w *Watcher) Stop() {
	w.closeOnce.Do(func() {
		close(w.stop)
		w.wg.Wait()
		w.debounceMu.Lock()
		w.stopped = true
		if w.debounceTimer != nil {
			w.debounceTimer.Stop()
		}
		w.debounceMu.Unlock()
		// Wait for any flush() callback that was already mid-execution
		// when Stop began. Their send-on-w.events is guarded by a
		// select on w.stop, so they will fall through quickly — but
		// they MUST complete before close(w.events) to avoid the
		// "send on closed channel" panic.
		w.flushWG.Wait()
		close(w.events)
	})
}

// runFsnotify pulls from the kernel watcher and forwards .md events
// into the debouncer. Errors from the watcher are logged but not
// propagated — the watcher is best-effort; the poll fallback covers
// missed events.
func (w *Watcher) runFsnotify(fw *fsnotify.Watcher) {
	defer w.wg.Done()
	defer func() { _ = fw.Close() }()
	for {
		select {
		case <-w.stop:
			return
		case <-w.ctx.Done():
			return
		case ev, ok := <-fw.Events:
			if !ok {
				return
			}
			// fsnotify is non-recursive: a Watcher.Add() on /root
			// does NOT auto-watch subdirectories created later.
			// Without this, agent-side mkdir of e.g. .memory/daily/
			// goes undetected until the poll fallback ticks. Add
			// the new dir as soon as we see its Create event.
			if ev.Op&fsnotify.Create != 0 {
				// Lstat: a link to a directory is not a new subdirectory of
				// the tree, and watching its target would leave the tree.
				if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
					if addErr := w.cfg.hooks.addWatch(fw, ev.Name); addErr != nil {
						w.cfg.Logger.Warn("memory watcher: add new subdir",
							"path", ev.Name, "error", addErr)
					}
				}
			}
			if !isMarkdownEvent(ev) {
				continue
			}
			w.note(ev.Name)
		case err, ok := <-fw.Errors:
			if !ok {
				return
			}
			w.cfg.Logger.Warn("memory watcher fsnotify error", "error", err, "root", w.root)
		}
	}
}

// runPoll walks the watch root every PollInterval, comparing each
// `.md` file's mtime against the previous pass; any mtime change
// (or new file) is funnelled into the debouncer.
func (w *Watcher) runPoll() {
	defer w.wg.Done()
	snapshot := w.snapshot()
	if w.cfg.EmitInitialSnapshot {
		for path := range snapshot {
			select {
			case <-w.stop:
				return
			case <-w.ctx.Done():
				return
			default:
			}
			w.note(path)
		}
	}
	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			next := w.snapshot()
			for path, ts := range next {
				if prev, ok := snapshot[path]; !ok || !prev.Equal(ts) {
					w.note(path)
				}
			}
			snapshot = next
		}
	}
}

// snapshot walks the watch root and records each `.md` file's mtime.
// Failures on individual files are logged at debug level (via the
// configured logger at warn for surface-level errors) and skipped —
// a missing file is "removed", which the next snapshot pass will
// detect by its absence on the next walk. We intentionally don't
// emit OpRemoved today because consolidator/agent code treats reindex
// as the canonical action and missing files fall out of the FTS
// index on rebuild.
func (w *Watcher) snapshot() map[string]time.Time {
	m := make(map[string]time.Time, 16)
	filepath.Walk(w.root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(info.Name(), ".md") {
			return nil
		}
		m[path] = info.ModTime()
		return nil
	})
	if w.cfg.hooks.afterPollSnapshot != nil {
		w.cfg.hooks.afterPollSnapshot()
	}
	return m
}

// note accumulates path into the debounce batch and resets the timer.
// Concurrent callers (fsnotify + poll) coalesce into the same batch
// because debounceMu guards the shared state.
func (w *Watcher) note(path string) {
	w.debounceMu.Lock()
	defer w.debounceMu.Unlock()
	if w.stopped {
		return
	}
	w.pendingPaths[path] = struct{}{}
	if w.debounceTimer == nil {
		w.debounceTimer = time.AfterFunc(w.cfg.Debounce, w.flush)
		w.debounceActive = true
		return
	}
	if !w.debounceActive {
		w.debounceTimer.Reset(w.cfg.Debounce)
		w.debounceActive = true
	} else {
		// Reset the timer; AfterFunc.Reset returns whether the timer
		// had been stopped or expired — we don't care, the goal is
		// "extend the window by Debounce".
		w.debounceTimer.Reset(w.cfg.Debounce)
	}
}

// flush is called when the debounce window expires with no new
// activity. It captures the accumulated paths and emits one
// WatchEvent. A callback that starts after Stop returns without
// sending; one already joined either delivers or sees w.stop, and
// Stop waits for it before closing w.events.
func (w *Watcher) flush() {
	// Join flushWG under debounceMu, and only while Stop has not marked the
	// watcher stopped. A callback that starts after Stop took the lock returns
	// here; every one that joined before is waited for before close(w.events).
	// Adding outside the lock let a late callback join after Stop's Wait and
	// then send on the closed channel (#4814).
	w.debounceMu.Lock()
	if w.stopped {
		w.debounceMu.Unlock()
		return
	}
	w.flushWG.Add(1)
	defer w.flushWG.Done()
	paths := make([]string, 0, len(w.pendingPaths))
	for p := range w.pendingPaths {
		paths = append(paths, p)
	}
	w.pendingPaths = make(map[string]struct{})
	w.debounceActive = false
	w.debounceMu.Unlock()

	if len(paths) == 0 {
		return
	}
	ev := WatchEvent{Paths: paths, TS: time.Now()}
	select {
	case w.events <- ev:
	case <-w.stop:
	}
}

// isMarkdownEvent returns true if the event names a .md path AND the
// op is one we want to react to (Create/Write/Rename). Chmod events
// alone are noise. Remove events are skipped on the fsnotify path —
// the next reindex pass will drop the chunks from the FTS index
// when the file is absent.
func isMarkdownEvent(ev fsnotify.Event) bool {
	if !strings.HasSuffix(ev.Name, ".md") {
		return false
	}
	if ev.Op&fsnotify.Chmod != 0 && ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) == 0 {
		return false
	}
	return true
}

// addRecursiveWatch registers `root` and every existing subdirectory
// with the fsnotify watcher. fsnotify does not recurse by default —
// missing this would mean writes into `.memory/daily/` go undetected.
//
// A failure to watch root itself is returned: the kernel watcher is
// useless without it. Failures on individual subdirectories (EACCES,
// ENOSPC from an exhausted fs.inotify.max_user_watches) are logged and
// skipped only when the poll fallback covers those directories. Without
// polling, incomplete coverage is an error and the caller closes the watcher.
func addRecursiveWatch(fw *fsnotify.Watcher, root string, hooks fsnotifyHooks, logger *slog.Logger, pollFallback bool) error {
	if logger == nil {
		logger = slog.Default()
	}
	var watchErr error
	skipped := 0
	walkErr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if !info.IsDir() {
			return nil
		}
		addErr := hooks.addWatch(fw, path)
		if addErr == nil {
			return nil
		}
		if path == root || !pollFallback {
			watchErr = fmt.Errorf("watch %q: %w", path, addErr)
			return filepath.SkipAll
		}
		skipped++
		logger.Warn("memory watcher: cannot watch subdirectory, relying on poll fallback for it",
			"path", path, "error", addErr)
		return nil
	})
	if watchErr != nil {
		return watchErr
	}
	if walkErr != nil {
		return walkErr
	}
	if skipped > 0 {
		logger.Warn("memory watcher: some subdirectories are not watched by fsnotify",
			"root", root, "skipped", skipped)
	}
	return nil
}
