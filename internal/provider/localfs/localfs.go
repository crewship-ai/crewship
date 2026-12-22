package localfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/safepath"
	"github.com/fsnotify/fsnotify"
)

var _ provider.StorageProvider = (*Provider)(nil)

// Provider implements StorageProvider using the local filesystem. All paths
// are resolved relative to basePath with symlink-aware path traversal protection.
type Provider struct {
	basePath string

	// mu guards closed and every watchers.Add. A sync.WaitGroup panics with
	// "reused before previous Wait has returned" if an Add lands while a Wait
	// is in flight, so a Watch starting while WaitWatchers drains must be
	// refused rather than counted.
	mu       sync.Mutex
	closed   bool
	watchers sync.WaitGroup
}

// ErrWatchersClosed is returned by Watch once WaitWatchers has been called.
// Waiting is terminal: the provider stays usable for plain file operations,
// but it accepts no new watches.
var ErrWatchersClosed = errors.New("localfs: provider watchers closed")

// New creates a local filesystem Provider rooted at basePath, creating the
// directory if it does not exist.
//
// Mode 0775 matches Write/EnsureDir so a base dir created here is also
// group-writable for sibling processes (agent uid vs crewshipd uid on
// the same shared bind-mount).
func New(basePath string) (*Provider, error) {
	if err := os.MkdirAll(basePath, 0775); err != nil {
		return nil, fmt.Errorf("create base dir %s: %w", basePath, err)
	}
	return &Provider{basePath: basePath}, nil
}

// resolve validates a caller-supplied path and returns it as a clean
// base-relative path — the form every filesystem operation in this package
// hands to an *os.Root (see openRoot).
//
// It rejects lexical traversal ("../"), and for paths that already exist it
// resolves symlinks and re-checks containment (V-09) so an in-base symlink is
// followed exactly as before while an escaping one is refused with a message
// naming the cause.
//
// resolve is the *diagnosis*, not the enforcement: a path whose leaf does not
// exist yet cannot be symlink-resolved at all, so resolve alone could never
// see a symlinked intermediate component. os.Root is what enforces
// containment for those — see openRoot.
func (p *Provider) resolve(path string) (string, error) {
	full := filepath.Join(p.basePath, filepath.Clean(path))
	rel, err := filepath.Rel(p.basePath, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path traversal detected: %s", path)
	}
	// V-09: Resolve symlinks and re-check containment to prevent symlink escape
	realBase, baseErr := filepath.EvalSymlinks(p.basePath)
	if baseErr != nil {
		return "", fmt.Errorf("resolve base path: %w", baseErr)
	}
	// The deepest part of the path that exists is what a link can redirect:
	// a file or directory still to be created follows its existing parent.
	probe := full
	for {
		realProbe, evalErr := filepath.EvalSymlinks(probe)
		if evalErr == nil {
			if !strings.HasPrefix(realProbe, realBase+string(os.PathSeparator)) && realProbe != realBase {
				return "", fmt.Errorf("path traversal detected (symlink): %s: %w", path, safepath.ErrLink)
			}
			// Every path belongs to one crew (or one server-owned area). An
			// agent can plant a link in its own directory, so a link must
			// not carry the path into another crew's or area's directory,
			// which the base-wide check above would allow.
			if unit, uerr := filepath.EvalSymlinks(filepath.Join(p.basePath, storageUnit(rel))); uerr == nil {
				if realProbe != unit && !strings.HasPrefix(realProbe, unit+string(os.PathSeparator)) {
					return "", fmt.Errorf("path traversal detected (link leaves its directory): %s: %w", path, safepath.ErrLink)
				}
			}
			if probe == full {
				// Re-derive the relative path from the *resolved* pair so an
				// in-base symlink keeps resolving to its real target.
				if resolvedRel, relErr := filepath.Rel(realBase, realProbe); relErr == nil {
					rel = resolvedRel
				}
			}
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe || !strings.HasPrefix(parent, p.basePath) {
			break
		}
		probe = parent
	}
	return rel, nil
}

// storageUnit is the part of a base-relative path that owns everything below
// it: the crew directory, or the crew's entry under the areas that hold one
// directory per crew or workspace. A link may move a path inside its unit,
// never to another.
func storageUnit(rel string) string {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	if len(parts) == 1 {
		// A single element is a crew directory (or a file) at the top of the
		// base, not something below one: there is no unit to confine to.
		return "."
	}
	switch parts[0] {
	case "crews", "workspaces", "attachments":
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// resolveAbs is resolve for the one consumer that cannot take a relative path
// and a root: fsnotify watches a directory by name, not by descriptor.
func (p *Provider) resolveAbs(path string) (string, error) {
	rel, err := p.resolve(path)
	if err != nil {
		return "", err
	}
	return filepath.Join(p.basePath, rel), nil
}

// openRoot resolves path and opens a traversal-resistant handle on the base
// directory. The caller operates on the returned base-relative path via the
// Root's methods and must Close the Root.
//
// Why a Root rather than os.Open(filepath.Join(base, path)): os.Root
// validates every component as it walks (one openat per component) and
// refuses any symlink that leaves the root. The previous resolve-then-join
// form left a hole for targets that do not exist yet — EvalSymlinks fails on
// a missing leaf, so the *unresolved* path was returned and os.Create would
// happily follow "a" in "a/b/new.txt" when "a" was a symlink an agent had
// planted in the shared bind-mount. Agent containers write into this tree at
// a different uid, so planting that symlink is inside the threat model.
//
// One narrowing that comes with Root: an *absolute* symlink is refused even
// when it points back inside the base. Relative in-base symlinks, and
// absolute ones on an already-existing target (resolve rewrites those to
// their real path above), keep working.
func (p *Provider) openRoot(path string, create bool) (*scopedRoot, string, error) {
	rel, err := p.resolve(path)
	if err != nil {
		return nil, "", err
	}
	root, err := p.openUnit(rel, create)
	return root, rel, err
}

// openUnit opens the storage unit that holds rel.
func (p *Provider) openUnit(rel string, create bool) (*scopedRoot, error) {
	// One root per storage unit, never one on the whole base: a link an
	// agent planted inside its own directory is then confined to it by the
	// root itself, for existing and not-yet-existing targets alike.
	unit := storageUnit(rel)
	base, err := os.OpenRoot(p.basePath)
	if err != nil {
		return nil, fmt.Errorf("open storage root: %w", err)
	}
	if unit == "." {
		return &scopedRoot{root: base, unit: unit}, nil
	}
	defer base.Close()
	if beforeUnitCreate != nil {
		beforeUnitCreate()
	}
	// The unit is created and opened through the base's root, so no link on
	// the way can carry either step out of the storage tree.
	if create {
		if err := base.MkdirAll(unit, 0775); err != nil {
			return nil, fmt.Errorf("create parent dir: %w", err)
		}
	}
	root, err := base.OpenRoot(unit)
	if err != nil {
		return nil, fmt.Errorf("open storage root: %w", err)
	}
	return &scopedRoot{root: root, unit: unit}, nil
}

// openPlace opens the storage unit of path for a change and returns path
// relative to it. Unlike openRoot it keeps the path as the caller spelled it:
// a change lands at the path that was authorized or not at all, so nothing
// below the unit may be a symbolic link (safepath.ErrLink).
func (p *Provider) openPlace(path string, create bool) (*scopedRoot, string, error) {
	// resolve names a link that leaves the unit.
	if _, err := p.resolve(path); err != nil {
		return nil, "", err
	}
	rel := cleanRel(path)
	unit, err := p.openUnit(rel, create)
	if err != nil {
		return nil, "", err
	}
	return unit, unit.in(rel), nil
}

// cleanRel is path relative to the storage base; resolve has refused one that
// leaves it.
func cleanRel(path string) string {
	return filepath.Clean(strings.TrimLeft(filepath.Clean(path), string(os.PathSeparator)))
}

// IsLink reports whether path itself is a symbolic link.
func (p *Provider) IsLink(_ context.Context, path string) bool {
	dir, leaf, err := p.openParent(path, false)
	if err != nil {
		return false
	}
	defer dir.Close()
	st, err := dir.Lstat(leaf)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

// DeleteLink removes the symbolic link at path and refuses anything else. A
// folder that takes the link's place after the check stays with everything it
// holds; only a single file or an empty folder could still be removed then.
func (p *Provider) DeleteLink(_ context.Context, path string) error {
	dir, leaf, err := p.openParent(path, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	st, err := dir.Lstat(leaf)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("not a link: %s", path)
	}
	return dir.Remove(leaf)
}

// newDirMode is the mode of folders created here: the agent's group writes
// into them too.
const newDirMode = 0775

// openParent opens the folder that holds path, creating it when create is set,
// and returns the last element of path. It says nothing about that element: it
// may be a link that leads anywhere, and the caller decides what to do with it.
func (p *Provider) openParent(path string, create bool) (*os.Root, string, error) {
	rel := cleanRel(path)
	if !filepath.IsLocal(rel) {
		return nil, "", fmt.Errorf("path traversal detected: %s", path)
	}
	if _, err := p.resolve(filepath.Dir(rel)); err != nil {
		return nil, "", err
	}
	unit, err := p.openUnit(rel, create)
	if err != nil {
		return nil, "", err
	}
	defer unit.Close()
	name := unit.in(rel)
	var mode fs.FileMode
	if create {
		mode = newDirMode
	}
	dir, err := safepath.OpenPlainDir(unit.root, filepath.Dir(name), mode)
	if err != nil {
		if create {
			err = fmt.Errorf("create parent dir: %w", err)
		}
		return nil, "", err
	}
	return dir, filepath.Base(name), nil
}

// CheckPath returns safepath.ErrLink when a folder on the way to path is a
// symbolic link; path itself may be one. A folder that is missing or cannot be read is no objection.
func (p *Provider) CheckPath(_ context.Context, path string) error {
	dir, _, err := p.openParent(path, false)
	if err == nil {
		return dir.Close()
	}
	if errors.Is(err, safepath.ErrLink) {
		return err
	}
	return nil
}

// beforeUnitCreate is a test seam: it runs after the path check and before
// the unit is created or opened.
var beforeUnitCreate func()

// openRegular opens a regular file and nothing else. An agent can put a named
// pipe or a device in its tree, and reading one would hold the request.
func openRegular(root *scopedRoot, rel, path string) (*os.File, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return f, nil
}

// Read opens the file at the given path for reading.
func (p *Provider) Read(_ context.Context, path string) (io.ReadCloser, error) {
	root, rel, err := p.openRoot(path, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// A plain return would hand the caller a non-nil reader holding a nil file.
	f, err := openRegular(root, rel, path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ErrGuardedFile is returned by ReadDirect and ReadPlain when the opened file
// is one of the guarded files.
var ErrGuardedFile = errors.New("guarded file")

// ReadPlain is ReadDirect for a caller that hands the bytes to a wider
// audience than the crew: a file with another name (a hard link) is refused as
// well, so the file served is the one the path names.
func (p *Provider) ReadPlain(ctx context.Context, path string, names []string) (io.ReadCloser, error) {
	base, err := os.OpenRoot(p.basePath)
	if err != nil {
		return nil, fmt.Errorf("open storage root: %w", err)
	}
	defer base.Close()
	f, err := safepath.OpenPlainFile(base, filepath.FromSlash(path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if len(names) > 0 {
		root, _, err := p.openRoot(path, false)
		if err == nil {
			err = refuseGuarded(ctx, root, f, names)
			_ = root.Close()
		}
		if err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

// ReadDirect opens the file at path without following a symbolic link: one at
// path or on the way to it is refused with safepath.ErrLink. It then refuses
// the file with ErrGuardedFile when it matches the identity of a protected
// name at an agent root or a run's output directory.
//
// That comparison is by file identity (device and inode) of the descriptor
// that was opened, so it holds for a hard link too. A failure to inspect the
// protected directories or their candidates stops the read.
func (p *Provider) ReadDirect(ctx context.Context, path string, names []string) (io.ReadCloser, error) {
	unit, name, err := p.openPlace(path, false)
	if err != nil {
		return nil, err
	}
	defer unit.Close()
	f, err := safepath.OpenUnlinkedPath(unit.root, name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if len(names) > 0 {
		if err := refuseGuarded(ctx, unit, f, names); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

// LinkTarget returns the path that path leads to through symbolic links, when
// it exists and lies in the same storage unit. Who may read it is a separate
// decision: the answer is a name, not a permission.
func (p *Provider) LinkTarget(path string) (string, bool) {
	rel, err := p.resolve(path)
	if err != nil || rel == cleanRel(path) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// refuseGuarded returns ErrGuardedFile when f is one of the guarded files.
func refuseGuarded(ctx context.Context, root *scopedRoot, f *os.File, names []string) error {
	opened, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", f.Name(), err)
	}
	ctx, cancel := context.WithTimeout(ctx, safepath.CrewConfigScanTimeout)
	defer cancel()
	open := func(name string) (*os.File, error) { return safepath.OpenCrewConfigDirectory(root.root, name) }
	return safepath.VisitCrewConfigDirs(ctx, open, root.root.Stat, func(dir string) error {
		for _, name := range names {
			guarded, err := root.root.Stat(filepath.Join(dir, filepath.FromSlash(name)))
			if safepath.MissingConfigCandidate(err) {
				continue
			}
			if err != nil {
				return err
			}
			if os.SameFile(opened, guarded) {
				return ErrGuardedFile
			}
		}
		return nil
	})
}

// Write creates or overwrites the file at path with content from r.
//
// On a shared bind-mount where files may have been created by another
// uid (e.g. the agent container at uid 1001 while crewshipd runs as
// uid 1000), os.Create can fail with EACCES on an existing file even
// though the calling process has group-write via the bind-mount setgid
// + group-shared layout. The retry is unlink + create, which works when the
// parent dir is writable for our uid/gid.
//
// The file written is the one path names: a symbolic link at path or on the
// way to it is refused with safepath.ErrLink before anything changes.
func (p *Provider) Write(_ context.Context, path string, r io.Reader) error {
	dir, leaf, err := p.openParent(path, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	if st, statErr := dir.Lstat(leaf); statErr == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refuse symlink target: %s: %w", path, safepath.ErrLink)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type at %s", path)
		}
	}
	f, existed, err := safepath.CreatePlainFile(dir, leaf, 0666)
	if existed && errors.Is(err, fs.ErrPermission) {
		// Last-resort: unlink and recreate. Works when the parent dir
		// is group-writable to us. Files we recreate this way drop
		// previous ownership; the entrypoint sets umask 0002 so
		// future writes from agent-side land at 0664 instead of 0644.
		// Neither step follows a link.
		if rmErr := dir.Remove(leaf); rmErr == nil {
			f, existed, err = safepath.CreatePlainFile(dir, leaf, 0666)
		}
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer f.Close()
	if existed {
		// Best-effort: keep the file writable for the agent's group. We may
		// not own it.
		_ = f.Chmod(0664)
	}
	if _, err := io.Copy(f, r); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// List returns file entries in the given directory (non-recursive).
func (p *Provider) List(_ context.Context, dir string) ([]provider.FileInfo, error) {
	root, rel, err := p.openRoot(dir, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()

	d, err := root.Open(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read dir %s: %w", dir, err)
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read dir %s: %w", dir, err)
	}

	var files []provider.FileInfo
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, provider.FileInfo{
			Path:    filepath.Join(rel, e.Name()),
			Name:    e.Name(),
			Size:    info.Size(),
			IsDir:   e.IsDir(),
			ModTime: info.ModTime(),
		})
	}
	return files, nil
}

// ListRecursive walks the directory tree and returns all file entries.
func (p *Provider) ListRecursive(_ context.Context, dir string) ([]provider.FileInfo, error) {
	root, rel, err := p.openRoot(dir, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()

	// Walking root.FS() keeps the traversal inside the Root: every entry is
	// reached through the root's descriptor, and the reported paths are
	// already base-relative (no filepath.Rel against a base whose textual
	// form may differ from its resolved one — the macOS /var → /private/var
	// drift the old code papered over).
	start := filepath.ToSlash(rel)
	var files []provider.FileInfo
	err = fs.WalkDir(root.FS(), start, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == start {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		files = append(files, provider.FileInfo{
			Path:    filepath.FromSlash(path),
			Name:    d.Name(),
			Size:    info.Size(),
			IsDir:   d.IsDir(),
			ModTime: info.ModTime(),
		})
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("walk dir %s: %w", dir, err)
	}
	return files, nil
}

// Delete removes the file or directory at path (recursively if a directory).
//
// Deleting the base directory itself is refused: a caller that reaches here
// with an empty or "." path has lost track of what it is removing, and the
// old behaviour (os.RemoveAll(basePath)) wiped every crew's output.
//
// A symbolic link at path is removed itself, never what it leads to; one on
// the way to path is refused with safepath.ErrLink.
func (p *Provider) Delete(_ context.Context, path string) error {
	if cleanRel(path) == "." {
		return fmt.Errorf("refuse to delete the storage root: %s", path)
	}
	dir, leaf, err := p.openParent(path, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer dir.Close()
	return dir.RemoveAll(leaf)
}

// ErrCrossUnit is Rename's answer for two paths in different storage units
// (an agent's home and a crew's shared tree): the caller copies instead.
var ErrCrossUnit = errors.New("rename across storage units")

// Rename moves from to to inside one storage unit, never over an existing
// name (fs.ErrExist). A symbolic link at from, or on the way to either path,
// is refused with safepath.ErrLink.
//
// The folders are checked before the rename, which then runs by path. A link
// swapped in between can redirect it only within the same storage unit.
func (p *Provider) Rename(_ context.Context, from, to string) error {
	if cleanRel(from) == "." || cleanRel(to) == "." {
		return fmt.Errorf("refuse to rename the storage root")
	}
	unit, nameFrom, err := p.openPlace(from, false)
	if err != nil {
		return err
	}
	defer unit.Close()
	if _, err := p.resolve(to); err != nil {
		return err
	}
	if storageUnit(cleanRel(to)) != unit.unit {
		return ErrCrossUnit
	}
	nameTo := unit.in(cleanRel(to))
	src, err := safepath.OpenPlainDir(unit.root, filepath.Dir(nameFrom), 0)
	if err != nil {
		return err
	}
	defer src.Close()
	if st, err := src.Lstat(filepath.Base(nameFrom)); err != nil {
		return err
	} else if st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refuse symlink source: %s: %w", from, safepath.ErrLink)
	}
	dst, err := safepath.OpenPlainDir(unit.root, filepath.Dir(nameTo), newDirMode)
	if err != nil {
		return fmt.Errorf("create parent dir: %w", err)
	}
	defer dst.Close()
	if _, err := dst.Lstat(filepath.Base(nameTo)); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return unit.root.Rename(nameFrom, nameTo)
}

// Exists reports whether a file or directory exists at the given path.
func (p *Provider) Exists(_ context.Context, path string) (bool, error) {
	root, rel, err := p.openRoot(path, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer root.Close()
	_, err = root.Stat(rel)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// EnsureDir creates the directory at path if it does not already exist. A
// symbolic link at path or on the way to it is refused with safepath.ErrLink.
func (p *Provider) EnsureDir(_ context.Context, path string) error {
	unit, name, err := p.openPlace(path, true)
	if err != nil {
		return err
	}
	defer unit.Close()
	dir, err := safepath.OpenPlainDir(unit.root, name, newDirMode)
	if err != nil {
		return err
	}
	return dir.Close()
}

// WaitWatchers blocks until every goroutine started by Watch has observed its
// context cancellation and released the underlying fsnotify watcher.
//
// Callers that delete a watched tree must cancel, then WaitWatchers, then
// delete — never delete while the watcher is still closing. On the kqueue
// backends (macOS, *BSD) fsnotify holds one descriptor per watched file and
// closes them all inside Watcher.Close; if a flood of NOTE_DELETE arrives at
// the same time, fsnotify v1.10.1 can close the same descriptor twice (its
// readEvents→remove path drops the watches lock between the map lookup and
// the unix.Close that Close is doing concurrently). The second close lands on
// whatever descriptor the process has since opened for that number — in CI
// that was the directory fd of an unrelated parallel test's os.RemoveAll,
// which then failed with EBADF. See #1286.
// Waiting is terminal for watches: afterwards Watch returns
// ErrWatchersClosed, so a watch starting concurrently cannot be counted into
// a WaitGroup that is already being waited on.
func (p *Provider) WaitWatchers() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()

	p.watchers.Wait()
}

// Watch starts watching the directory tree for filesystem changes, sending
// events to the provided channel until ctx is cancelled. Shutdown is
// asynchronous; use WaitWatchers to block until it has completed.
func (p *Provider) Watch(ctx context.Context, dir string, events chan<- provider.FileEvent) error {
	full, err := p.resolveAbs(dir)
	if err != nil {
		return err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create watcher: %w", err)
	}

	if err := addRecursive(watcher, full); err != nil {
		watcher.Close()
		return fmt.Errorf("watch %s: %w", dir, err)
	}

	// Register under the lock so the Add cannot race WaitWatchers' Wait.
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		watcher.Close()
		return ErrWatchersClosed
	}
	p.watchers.Add(1)
	p.mu.Unlock()

	go func() {
		// Done last: WaitWatchers must not release until the descriptors are
		// actually gone, so watcher.Close has to run first.
		defer p.watchers.Done()
		defer watcher.Close()
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				fe := p.toFileEvent(event, full)
				if fe != nil {
					select {
					case events <- *fe:
					case <-ctx.Done():
						return
					}
				}
				if event.Has(fsnotify.Create) {
					if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
						_ = watcher.Add(event.Name)
					}
				}
			case _, ok := <-watcher.Errors:
				if !ok {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	return nil
}

func (p *Provider) toFileEvent(event fsnotify.Event, baseDir string) *provider.FileEvent {
	rel, err := filepath.Rel(baseDir, event.Name)
	if err != nil {
		return nil
	}

	var op string
	switch {
	case event.Has(fsnotify.Create):
		op = "create"
	case event.Has(fsnotify.Write):
		op = "write"
	case event.Has(fsnotify.Remove):
		op = "remove"
	case event.Has(fsnotify.Rename):
		op = "rename"
	default:
		return nil
	}

	var size int64
	if info, err := os.Stat(event.Name); err == nil {
		size = info.Size()
	}

	agent := extractAgent(rel)

	return &provider.FileEvent{
		Op:    op,
		Path:  rel,
		Agent: agent,
		Size:  size,
	}
}

func extractAgent(relPath string) string {
	parts := strings.SplitN(relPath, string(filepath.Separator), 2)
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

func addRecursive(w *fsnotify.Watcher, dir string) error {
	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return w.Add(path)
		}
		return nil
	})
}
