package memory

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
)

// writeFileDurable persists content at path with crash-durable, atomic
// semantics: write to a sibling tempfile, fsync it, atomically rename it
// over the target, then fsync the parent directory so the rename's
// directory entry is on stable storage before we return. A reader
// concurrent with the write sees either the whole old file or the whole
// new one, never a torn/truncated intermediate.
//
// This is the durability half of fix 2a — "a memory.write that returns
// success must be durably recorded" — grounded in the Write-Ahead
// Logging discipline (Mohan et al., ARIES 1992): never ACK a write until
// it is fsync'd. The plain os.WriteFile it replaces only reaches the page
// cache and truncates in place, so a crash after "ok" loses the write and
// an interrupted write corrupts the file. Extracted from WriteFile's
// internal temp+fsync+rename core so both the agent-facing memory.write
// dispatcher and the higher-level WriteFile share one durability path.
//
// On any failure the target is left untouched and the tempfile is
// cleaned up, so the caller can safely surface an is_error result
// without having half-persisted anything.
// writeMemoryFileNoFollow writes content to path durably, refusing first if
// the final path component is an existing symlink (#1039). The host-side card
// writers (WritePeerCard, WriteUserModel) run with routine privilege and
// previously used os.WriteFile, which follows a planted final-component
// symlink and writes the card body THROUGH it to an arbitrary host path — a
// confused-deputy write. writeFileDurable's rename already replaces a symlink
// rather than writing through it; the explicit Lstat turns a planted link into
// a loud refusal (and an attack signal) instead of a silent clobber.
// afterDurableTemp is a test seam: it runs once the temporary file exists,
// so a test can change the directory chain at the one moment a check-then-
// write implementation would be exposed.
var afterDurableTemp func()

func writeMemoryFileNoFollow(path string, content []byte, perm os.FileMode) error {
	if root, rel, ok, err := crewRootFor(path); ok {
		if err != nil {
			return err
		}
		defer root.Close()
		if fi, lerr := root.Lstat(rel); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlinked path: %s", path)
		}
		return writeFileDurableRoot(root, rel, content, perm, false)
	}
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlinked path: %s", path)
	}
	return writeFileDurable(path, content, perm)
}

// WriteFileDurable is the exported form of writeFileDurable for callers
// outside package memory (internal/consolidate's proposal staging and
// lesson-file writers) that need the same crash-safe write-temp +
// fsync + atomic-rename + fsync-parent-dir semantics for a whole-file
// overwrite. Same contract as the unexported form: on any failure the
// target path is left untouched and the tempfile is cleaned up.
func WriteFileDurable(path string, content []byte, perm os.FileMode) error {
	return writeFileDurable(path, content, perm)
}

// WriteFileDurableRoot is WriteFileDurable anchored to an already-open root.
// Renaming the directory after the root is opened cannot redirect the write.
func WriteFileDurableRoot(root *os.Root, name string, content []byte, perm os.FileMode) error {
	return writeFileDurableRoot(root, name, content, perm, false)
}

// WriteFileDurableRootExactMode publishes within root with the exact requested
// permission bits, independent of umask. The tempfile starts private; chmod
// is applied before fsync and rename. Root confines all path operations.
func WriteFileDurableRootExactMode(root *os.Root, name string, content []byte, perm os.FileMode) error {
	return writeFileDurableRoot(root, name, content, perm, true)
}

func writeFileDurableRoot(root *os.Root, name string, content []byte, perm os.FileMode, exactMode bool) error {
	temp, err := prepareFileDurableRoot(root, name, content, perm, exactMode)
	if err != nil {
		return err
	}
	return temp.publish()
}

// durableTemp is the first half of a durable write: the content is in a
// sibling tempfile that is written, fsynced and closed, but not yet visible
// under the target name. publish is the second half (atomic rename, fsync of
// the parent directory). Splitting them lets a caller run a check between the
// two with nothing left to do after it but the rename itself (the memory
// publication fence, INV-6).
//
// Exactly one of publish or discard must be called. Both release what the
// prepare step holds, and both remove the tempfile on every path that does
// not end with it renamed over the target.
type durableTemp struct {
	root     *os.Root // non-nil for a rooted write: tmp and target are names under it
	ownsRoot bool     // close root when done
	tmp      string
	target   string
	done     bool
}

func (t *durableTemp) remove() {
	if t.root != nil {
		_ = t.root.Remove(t.tmp)
		return
	}
	_ = os.Remove(t.tmp)
}

func (t *durableTemp) release() {
	if t.ownsRoot && t.root != nil {
		_ = t.root.Close()
	}
}

// discard removes the prepared tempfile. The target is untouched. Safe to call
// after publish (it is then a no-op), so callers can defer it.
func (t *durableTemp) discard() {
	if t == nil || t.done {
		return
	}
	t.done = true
	t.remove()
	t.release()
}

// publish renames the prepared tempfile over the target and fsyncs the parent
// directory. A failed rename removes the tempfile and leaves the target as it
// was. A failure after the rename (the directory fsync) is reported, but the
// new content is already at the target and is not rolled back.
func (t *durableTemp) publish() error {
	if t == nil || t.done {
		return fmt.Errorf("durable write: tempfile already published or discarded")
	}
	t.done = true
	defer t.release()
	var dir *os.File
	if t.root != nil {
		if err := t.root.Rename(t.tmp, t.target); err != nil {
			t.remove()
			return fmt.Errorf("atomic rename: %w", err)
		}
		var openErr error
		dir, openErr = t.root.Open(filepath.Dir(t.target))
		if openErr != nil {
			return fmt.Errorf("open parent dir for fsync: %w", openErr)
		}
	} else {
		if err := os.Rename(t.tmp, t.target); err != nil {
			t.remove()
			return fmt.Errorf("atomic rename: %w", err)
		}
		// fsync the parent dir so the rename's directory-entry update is
		// durable — on ext4/xfs a crash between rename and the next flush can
		// otherwise revive the prior entry. Data file is already at the
		// target, so we do not roll back on dir-fsync failure.
		var openErr error
		dir, openErr = os.Open(filepath.Dir(t.target))
		if openErr != nil {
			return fmt.Errorf("open parent dir for fsync: %w", openErr)
		}
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return fmt.Errorf("fsync parent dir: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close parent dir: %w", closeErr)
	}
	return nil
}

// prepareFileDurableRoot writes, fsyncs and closes the tempfile for a rooted
// durable write. On error nothing is left behind.
func prepareFileDurableRoot(root *os.Root, name string, content []byte, perm os.FileMode, exactMode bool) (*durableTemp, error) {
	if root == nil {
		return nil, fmt.Errorf("durable root is nil")
	}
	var randBuf [8]byte
	if _, rerr := rand.Read(randBuf[:]); rerr != nil {
		return nil, fmt.Errorf("rand for tempname: %w", rerr)
	}
	tmpName := name + ".tmp." + hex.EncodeToString(randBuf[:])
	shared := false
	if parent, statErr := root.Stat(filepath.Dir(name)); statErr == nil {
		shared = !exactMode && isSharedDir(parent)
	}
	createMode := perm
	if exactMode {
		createMode = 0600
	}
	f, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, createMode)
	if err != nil {
		return nil, fmt.Errorf("open tempfile: %w", err)
	}
	cleanup := func() { _ = root.Remove(tmpName) }
	if afterDurableTemp != nil {
		afterDurableTemp()
	}
	if _, err = f.Write(content); err != nil {
		_ = f.Close()
		cleanup()
		return nil, fmt.Errorf("write tempfile: %w", err)
	}
	if exactMode {
		if err = f.Chmod(perm); err != nil {
			_ = f.Close()
			cleanup()
			return nil, fmt.Errorf("chmod tempfile: %w", err)
		}
	}
	if shared {
		// The umask strips the group write the next writer (another uid)
		// needs to replace this file (#4777); add it through the fd.
		if err = shareFile(f); err != nil {
			_ = f.Close()
			cleanup()
			return nil, fmt.Errorf("chmod tempfile: %w", err)
		}
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return nil, fmt.Errorf("fsync tempfile: %w", err)
	}
	if err = f.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("close tempfile: %w", err)
	}
	return &durableTemp{root: root, tmp: tmpName, target: name}, nil
}

// WriteFileNoFollow durably writes path while refusing an existing leaf symlink.
func WriteFileNoFollow(path string, content []byte, perm os.FileMode) error {
	return writeMemoryFileNoFollow(path, content, perm)
}

func writeFileDurable(path string, content []byte, perm os.FileMode) error {
	temp, err := prepareFileDurable(path, content, perm)
	if err != nil {
		return err
	}
	return temp.publish()
}

// prepareFileDurable is the prepare half of writeFileDurable. A path inside
// the crew tree is prepared under a root opened here; the returned
// durableTemp owns that root until publish or discard.
func prepareFileDurable(path string, content []byte, perm os.FileMode) (*durableTemp, error) {
	if root, rel, ok, err := crewRootFor(path); ok {
		if err != nil {
			return nil, err
		}
		temp, err := prepareFileDurableRoot(root, rel, content, perm, false)
		if err != nil {
			_ = root.Close()
			return nil, err
		}
		temp.ownsRoot = true
		return temp, nil
	}
	var randBuf [8]byte
	if _, rerr := rand.Read(randBuf[:]); rerr != nil {
		return nil, fmt.Errorf("rand for tempname: %w", rerr)
	}
	tmpPath := path + ".tmp." + hex.EncodeToString(randBuf[:])
	shared := inSharedTree(filepath.Dir(path))

	// O_EXCL so we never adopt a crashed writer's leftover tempfile.
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return nil, fmt.Errorf("open tempfile: %w", err)
	}
	cleanup := func() { _ = os.Remove(tmpPath) }

	if _, err = f.Write(content); err != nil {
		_ = f.Close()
		cleanup()
		return nil, fmt.Errorf("write tempfile: %w", err)
	}
	if shared {
		// In the shared memory tree the rename publishes a file the next
		// writer (another uid) must be able to replace and edit; the umask
		// strips group write, so add it through the fd (#4777).
		if err = shareFile(f); err != nil {
			_ = f.Close()
			cleanup()
			return nil, fmt.Errorf("chmod tempfile: %w", err)
		}
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		cleanup()
		return nil, fmt.Errorf("fsync tempfile: %w", err)
	}
	if err = f.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("close tempfile: %w", err)
	}
	return &durableTemp{tmp: tmpPath, target: path}, nil
}
