package localfs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// pendingSaves is the folder at the storage root that names the temporary file
// of every save in progress, so that a server that stopped in the middle can
// remove them at its next start without searching every crew's files.
const pendingSaves = safepath.UnfinishedSavePrefix + "pending"

// saveStep is a test seam: it runs before the named step of a save and can
// fail it.
var saveStep func(step string, dir *os.Root, leaf string) error

// keepOwner gives a file the owner and group of another, or returns
// fs.ErrPermission. A variable, because a test cannot make foreign files.
var keepOwner = ownerOf

func atSaveStep(step string, dir *os.Root, leaf string) error {
	if saveStep == nil {
		return nil
	}
	return saveStep(step, dir, leaf)
}

// Write creates or replaces the file at path with content from r.
//
// The content goes to a temporary file in the same folder, which takes the
// name only when it is complete. A save that breaks off, because the
// connection dropped or the disk filled up, leaves the earlier file as it was.
//
// The file written is the one path names: a symbolic link at path or on the
// way to it is refused with safepath.ErrLink. The new file keeps the owner,
// group and permissions of the one it replaces. When the server may not give a
// file to that owner, which is the case for most files an agent made, Write
// returns fs.ErrPermission before it reads r, and the caller writes as the
// owner through the crew container.
//
// A name that was free at the start and is taken at the end is fs.ErrExist.
func (p *Provider) Write(ctx context.Context, path string, r io.Reader) error {
	return p.WriteIf(ctx, path, r, nil)
}

// WriteIf is Write that asks still, when it is set, right before the new file
// takes the name. An error from it leaves the earlier file and is returned.
func (p *Provider) WriteIf(_ context.Context, path string, r io.Reader, still func() error) error {
	dir, leaf, err := p.openParent(path, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	before, err := saveTarget(dir, leaf, path)
	if err != nil {
		return err
	}
	temp, done, err := p.startSave(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer done()
	// O_EXCL never follows a link and never opens what somebody else made.
	f, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	placed := false
	defer func() {
		_ = f.Close()
		if !placed {
			_ = dir.Remove(temp)
		}
	}()
	if err := takeAfter(f, before); err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := io.Copy(f, r); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := atSaveStep("sync", dir, leaf); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	// Without this a power cut after the rename could leave an empty file.
	if err := f.Sync(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if still != nil {
		if err := still(); err != nil {
			return err
		}
	}
	// The upload may have taken minutes: look again at what has the name now.
	now, err := saveTarget(dir, leaf, path)
	if err != nil {
		return err
	}
	if now != nil {
		if before == nil {
			return fmt.Errorf("create %s: %w", path, fs.ErrExist)
		}
		if err := takeAfter(f, now); err != nil {
			return fmt.Errorf("create %s: %w", path, err)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := atSaveStep("rename", dir, leaf); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	// Both names are single elements below the folder that is held open, so no
	// link can lead the rename elsewhere. A link that took the name since the
	// check is replaced, never followed.
	if now == nil {
		err = renameNew(dir, temp, leaf)
	} else {
		err = dir.Rename(temp, leaf)
	}
	if err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	placed = true
	return nil
}

// renameChecked is renameNew where the system cannot refuse a taken name itself.
func renameChecked(dir *os.Root, temp, leaf string) error {
	if _, err := dir.Lstat(leaf); err == nil {
		return fs.ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return dir.Rename(temp, leaf)
}

// saveTarget returns what has the name leaf in dir, nil when nothing has, and
// an error when it is not a regular file.
func saveTarget(dir *os.Root, leaf, path string) (fs.FileInfo, error) {
	st, err := dir.Lstat(leaf)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", path, err)
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refuse symlink target: %s: %w", path, safepath.ErrLink)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("unsupported file type at %s", path)
	}
	return st, nil
}

// takeAfter gives f the owner, group and permissions of old. The agent's group
// can always read and write a file that was saved over.
func takeAfter(f *os.File, old fs.FileInfo) error {
	if old == nil {
		return nil
	}
	if err := keepOwner(f, old); err != nil {
		return err
	}
	return f.Chmod(old.Mode().Perm() | 0660)
}

// startSave chooses the temporary name for a save of path and writes it down.
// done removes the note.
func (p *Provider) startSave(path string) (temp string, done func(), err error) {
	temp = safepath.UnfinishedSavePrefix + rand.Text()
	base, err := os.OpenRoot(p.basePath)
	if err != nil {
		return "", nil, err
	}
	notes, err := safepath.OpenPlainDir(base, pendingSaves, 0700)
	_ = base.Close()
	if err != nil {
		return "", nil, err
	}
	done = func() {
		_ = notes.Remove(temp)
		_ = notes.Close()
	}
	where := filepath.Join(filepath.Dir(cleanRel(path)), temp)
	if err := notes.WriteFile(temp, []byte(where), 0600); err != nil {
		done()
		return "", nil, err
	}
	return temp, done, nil
}

// RemoveUnfinishedSaves removes the temporary files of saves that a stopped
// server left behind and returns their number. Call it before the first save.
func (p *Provider) RemoveUnfinishedSaves() (int, error) {
	base, err := os.OpenRoot(p.basePath)
	if err != nil {
		return 0, err
	}
	notes, err := safepath.OpenPlainDir(base, pendingSaves, 0)
	_ = base.Close()
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer notes.Close()
	entries, err := fs.ReadDir(notes.FS(), ".")
	if err != nil {
		return 0, err
	}
	removed, failed := 0, error(nil)
	for _, e := range entries {
		where, err := notes.ReadFile(e.Name())
		// A note cut short by the stop names no file: it was not made yet.
		if err == nil && filepath.Base(string(where)) == e.Name() && safepath.IsUnfinishedSave(e.Name()) {
			var gone bool
			if gone, err = p.removeUnfinished(string(where)); gone {
				removed++
			}
		}
		if err == nil {
			err = notes.Remove(e.Name())
		}
		failed = errors.Join(failed, err)
	}
	return removed, failed
}

func (p *Provider) removeUnfinished(path string) (bool, error) {
	dir, leaf, err := p.openParent(path, false)
	if err == nil {
		err = dir.Remove(leaf)
		_ = dir.Close()
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, safepath.ErrLink) {
		return false, nil
	}
	return err == nil, err
}
