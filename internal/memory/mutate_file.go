package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// mutationFile pins the canonical file's parent for the whole operation.
// Only the trusted legacy constructor populates path. Rooted constructors
// carry root/name exclusively; ledger identity stays in the request.
type mutationFile struct {
	path         string
	root         *os.Root
	name         string
	missing      bool
	missingDaily bool

	// deniedWrite publishes the content when the host is refused write
	// access to the memory tree, and deniedLock is the host-owned sentinel
	// that serialises host writers. Boot recovery takes the same sentinel
	// but has no container writer.
	deniedWrite func(string, []byte, func() error) error
	fallback    *deniedFallbackLock
	deniedLock  string
}

func openMutationFile(storageRoot, path string, create bool) (*mutationFile, error) {
	if storageRoot == "" {
		// Trusted in-process/legacy callers retain their existing path contract.
		if create {
			if err := mkdirAllShared(filepath.Dir(path), 0o775); err != nil {
				return nil, fmt.Errorf("mkdir parent: %w", err)
			}
		}
		return &mutationFile{path: path}, nil
	}
	return openRootedMutationFile(storageRoot, path, create)
}

// openRootedMutationFile is the mandatory capability boundary for externally
// supplied paths. Unlike the trusted legacy wrapper, it has no unconfined I/O
// branch: all reads, parent creation and publication use pinned root handles.
func openRootedMutationFile(storageRoot, path string, create bool) (*mutationFile, error) {
	if storageRoot == "" {
		return nil, fmt.Errorf("memory mutation requires a storage root")
	}
	file := &mutationFile{}
	base, err := filepath.Abs(storageRoot)
	if err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(base, absolute)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return nil, os.ErrPermission
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	// The next open is relative to the previous descriptor, not an absolute
	// pathname. Reject symlinks even when they lead to a sibling inside storage.
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		created := false
		info, err := root.Lstat(part)
		if errors.Is(err, os.ErrNotExist) && create {
			err = root.Mkdir(part, 0o775)
			if err == nil {
				created = true
				parent, syncErr := root.Open(".")
				if syncErr == nil {
					syncErr = parent.Sync()
					_ = parent.Close()
				}
				if syncErr != nil {
					_ = root.Close()
					return nil, syncErr
				}
			}
			if err == nil || errors.Is(err, os.ErrExist) {
				info, err = root.Lstat(part)
			}
		}
		if err != nil {
			_ = root.Close()
			if errors.Is(err, os.ErrNotExist) && !create {
				file.missing = true
				file.missingDaily = part == "daily" && filepath.Base(filepath.Dir(rel)) == "daily"
				return file, nil
			}
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			_ = root.Close()
			return nil, os.ErrPermission
		}
		next, err := root.OpenRoot(part)
		if err != nil {
			_ = root.Close()
			return nil, err
		}
		opened, err := next.Stat(".")
		if err != nil || !os.SameFile(info, opened) {
			_ = next.Close()
			_ = root.Close()
			return nil, os.ErrPermission
		}
		if created {
			err = shareRootedChild(root, next, opened)
		}
		_ = root.Close()
		if err != nil {
			_ = next.Close()
			return nil, err
		}
		root = next
	}
	file.root, file.name = root, filepath.Base(rel)
	return file, nil
}

func (f *mutationFile) close() {
	if f.root != nil {
		_ = f.root.Close()
	}
}

func (f *mutationFile) read() ([]byte, error) {
	if f.missing {
		return nil, os.ErrNotExist
	}
	if f.root == nil {
		return readRegularNoFollow(f.path)
	}
	return readRegularRootNoFollow(f.root, f.name)
}

func readRegularRootNoFollow(root *os.Root, name string) ([]byte, error) {
	if root == nil {
		return nil, os.ErrPermission
	}
	file, err := openRootNoFollow(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", name)
	}
	return io.ReadAll(file)
}

func (f *mutationFile) write(expectedSHA string, content []byte) error {
	prepared, err := f.prepare(expectedSHA, content)
	if err != nil {
		return err
	}
	return prepared.publish(nil)
}

// preparedPublication is a canonical write that has done all of its I/O
// except the step that makes it visible. publish is that step and nothing
// else; discard abandons it and leaves no trace.
type preparedPublication struct {
	file        *mutationFile
	expectedSHA string
	content     []byte
	// temp is the durable tempfile beside the canonical file. nil means the
	// publication goes through deniedWrite (the host may not write the tree),
	// which has no local prepare step.
	temp *durableTemp
}

var errNeedsCrewWriter = errors.New("canonical lock unavailable to host, crew writer required")

// prepare does the durable half of the write: tempfile created beside the
// canonical file, written, fsynced and closed. On error nothing is left on
// disk.
func (f *mutationFile) prepare(expectedSHA string, content []byte) (*preparedPublication, error) {
	if f.fallback != nil && f.fallback.delegated {
		// Directory write access alone permits rename but cannot exclude
		// a crew writer. Leave the intent pending until inline recovery.
		if f.deniedWrite == nil {
			return nil, errNeedsCrewWriter
		}
		// The sidecar will acquire the canonical lock and verify the base.
		return &preparedPublication{file: f, expectedSHA: expectedSHA, content: content}, nil
	}
	var (
		temp *durableTemp
		err  error
	)
	if f.root == nil {
		temp, err = prepareFileDurable(f.path, content, 0o644)
	} else {
		temp, err = prepareFileDurableRoot(f.root, f.name, content, 0o644, false)
	}
	if err != nil {
		// An existing lock file can be writable even when its parent is
		// read-only. Keep the host sentinel while handing off the canonical
		// lock. The sidecar must acquire it and compare the base again.
		if f.fallback != nil && f.deniedWrite != nil && HostAccessDenied(err) {
			if err := f.fallback.delegate(); err != nil {
				return nil, err
			}
			return &preparedPublication{file: f, expectedSHA: expectedSHA, content: content}, nil
		}
		return nil, err
	}
	return &preparedPublication{file: f, content: content, temp: temp}, nil
}

// publish makes the prepared content the canonical file: the atomic rename and
// the parent-directory fsync, or the container-side write when the host is
// refused access.
func (p *preparedPublication) publish(fence func() error) error {
	if p.temp == nil {
		return p.file.deniedWrite(p.expectedSHA, p.content, fence)
	}
	if fence != nil {
		if err := fence(); err != nil {
			return err
		}
	}
	return p.temp.publish()
}

// discard removes the prepared tempfile. No-op after publish.
func (p *preparedPublication) discard() {
	if p != nil && p.temp != nil {
		p.temp.discard()
	}
}

func (f *mutationFile) lock() interface {
	Lock() error
	Unlock() error
} {
	var primary interface {
		Lock() error
		Unlock() error
	}
	if f.root == nil {
		primary = NewFileLock(f.path + ".lock")
	} else {
		primary = NewRootFileLock(f.root, f.name+".lock")
	}
	if f.deniedLock == "" {
		return primary
	}
	// Keep the lock itself as the source of publication authority for
	// both boot and inline recovery, including a missing daily directory.
	f.fallback = &deniedFallbackLock{fallback: f.deniedLock}
	if !f.missing {
		f.fallback.primary = primary
	}
	return f.fallback
}

// shareRootedChild updates only a directory already verified and pinned by
// openRootedMutationFile.
func shareRootedChild(parent, child *os.Root, info os.FileInfo) error {
	parentInfo, err := parent.Stat(".")
	if err != nil || !isSharedDir(parentInfo) {
		return err
	}
	if mode, ok := sharedDirTarget(info); ok {
		return child.Chmod(".", mode)
	}
	return nil
}

// HostAccessDenied reports whether a host-side write failed because this
// process lacks permission on the memory tree, the normal state of a
// rootless Podman installation where the tree belongs to the crew
// container's mapped uid. The explicit refusals of this package (symlinks,
// non-regular entries) return the bare os.ErrPermission sentinel and are
// not access denials.
func HostAccessDenied(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == syscall.EACCES || errno == syscall.EPERM)
}

// deniedLockPath is the host-owned sentinel used when the in-tree ".lock"
// cannot be opened. It is derived from the canonical path, so every server
// writer of one file contends on the same sentinel.
func deniedLockPath(storageRoot, path string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(path)))
	return filepath.Join(storageRoot, ".memory-locks", hex.EncodeToString(sum[:16])+".lock")
}

// Host writers always take the sentinel first so a sidecar can acquire
// the canonical lock without a second host writer overtaking the handoff.
type deniedFallbackLock struct {
	primary interface {
		Lock() error
		Unlock() error
	}
	fallback  string
	sentinel  interface{ Unlock() error }
	delegated bool
}

func (l *deniedFallbackLock) Lock() error {
	if err := os.MkdirAll(filepath.Dir(l.fallback), 0o700); err != nil {
		return fmt.Errorf("create host lock directory: %w", err)
	}
	host := NewFileLock(l.fallback)
	if err := host.Lock(); err != nil {
		return err
	}
	l.sentinel = host
	if l.primary != nil {
		err := l.primary.Lock()
		if err == nil {
			return nil
		}
		if !HostAccessDenied(err) {
			_ = host.Unlock()
			return err
		}
	}
	l.delegated = true
	return nil
}

func (l *deniedFallbackLock) delegate() error {
	if l.delegated {
		return nil
	}
	l.delegated = true
	return l.primary.Unlock()
}

func (l *deniedFallbackLock) Unlock() error {
	return errors.Join(l.delegate(), l.sentinel.Unlock())
}
