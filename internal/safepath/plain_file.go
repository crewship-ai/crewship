package safepath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrLink reports a path that goes through a symbolic link or, for
// OpenPlainFile, a file that also has another name (a hard link).
var ErrLink = errors.New("path is a link")

// ErrNotRegular reports a folder, a named pipe, a socket or a device where a
// regular file is required.
var ErrNotRegular = errors.New("not a regular file")

// afterPlainOpen is a test seam: it runs between an open and its check.
var afterPlainOpen func(name string)

// OpenPlainFile opens the regular file at name below root and refuses every
// link on the way with ErrLink. A caller that decided access by name can then
// rely on having opened the file of that name and no other.
//
// Each step is opened first and compared with its directory entry while the
// descriptor is held. A link swapped in or out around the open therefore
// cannot pass, and the identity compared cannot be reused meanwhile.
func OpenPlainFile(root *os.Root, name string) (*os.File, error) {
	file, info, err := openPlain(root, name)
	if err != nil {
		return nil, err
	}
	if err := checkSingleName(file, info); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// OpenUnlinkedPath is OpenPlainFile for a caller that serves hard links: only
// symbolic links are refused.
func OpenUnlinkedPath(root *os.Root, name string) (*os.File, error) {
	file, _, err := openPlain(root, name)
	return file, err
}

// OpenRegularFile opens the regular file at name below root for reading. Links
// that stay inside root are followed, root refuses the others. Anything that
// is not a regular file is refused, and a named pipe is refused without
// waiting for a writer: whoever can write to the folder can create one.
func OpenRegularFile(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	file, err := root.OpenFile(name, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrNotRegular
	}
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

func openPlain(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	if !filepath.IsLocal(name) {
		return nil, nil, fmt.Errorf("path is not local: %w", fs.ErrInvalid)
	}
	name = filepath.Clean(name)
	dir, err := OpenPlainDir(root, filepath.Dir(name), 0)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	return openPlainLeaf(dir, filepath.Base(name), os.O_RDONLY)
}

// openPlainLeaf opens the existing regular file leaf in dir.
func openPlainLeaf(dir *os.Root, leaf string, flag int) (*os.File, fs.FileInfo, error) {
	file, err := dir.OpenFile(leaf, flag|openNonblock, 0)
	if err != nil {
		return nil, nil, plainOpenError(dir, leaf, err)
	}
	info, err := file.Stat()
	if err == nil {
		err = checkPlainEntry(dir, leaf, info)
	}
	if err == nil && !info.Mode().IsRegular() {
		err = ErrNotRegular
	}
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

// OpenPlainDir opens the folder at name below root and refuses every symbolic
// link on the way with ErrLink. With a non-zero perm it creates the folders
// that are missing. The caller closes the returned root.
func OpenPlainDir(root *os.Root, name string, perm fs.FileMode) (*os.Root, error) {
	if !filepath.IsLocal(name) {
		return nil, fmt.Errorf("path is not local: %w", fs.ErrInvalid)
	}
	dir, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	name = filepath.Clean(name)
	if name == "." {
		return dir, nil
	}
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		next, err := openPlainPart(dir, part, perm)
		_ = dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func openPlainPart(dir *os.Root, part string, perm fs.FileMode) (*os.Root, error) {
	next, err := dir.OpenRoot(part)
	if err != nil {
		err = plainOpenError(dir, part, err)
		if perm == 0 || !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := dir.Mkdir(part, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if next, err = dir.OpenRoot(part); err != nil {
			return nil, plainOpenError(dir, part, err)
		}
	}
	opened, err := next.Stat(".")
	if err == nil {
		err = checkPlainEntry(dir, part, opened)
	}
	if err != nil {
		_ = next.Close()
		return nil, err
	}
	return next, nil
}

// CreatePlainFile opens leaf in dir for writing and empties it, or creates it.
// A symbolic link is refused with ErrLink before anything changes. existed
// reports whether the file was there already.
func CreatePlainFile(dir *os.Root, leaf string, perm fs.FileMode) (file *os.File, existed bool, err error) {
	file, _, err = openPlainLeaf(dir, leaf, os.O_WRONLY)
	if errors.Is(err, fs.ErrNotExist) {
		// O_EXCL never follows a link that appeared meanwhile.
		file, err = dir.OpenFile(leaf, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		return file, false, err
	}
	if err != nil {
		return nil, true, err
	}
	if err := file.Truncate(0); err != nil {
		_ = file.Close()
		return nil, true, err
	}
	return file, true, nil
}

// checkPlainEntry reports whether the open object is what name itself is in
// dir, rather than what a link of that name leads to.
func checkPlainEntry(dir *os.Root, name string, opened fs.FileInfo) error {
	if afterPlainOpen != nil {
		afterPlainOpen(name)
	}
	entry, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if entry.Mode()&fs.ModeSymlink != 0 || !os.SameFile(entry, opened) {
		return ErrLink
	}
	return nil
}

// plainOpenError names a link as the reason when the root refused to follow it.
func plainOpenError(dir *os.Root, name string, err error) error {
	if entry, lerr := dir.Lstat(name); lerr == nil && entry.Mode()&fs.ModeSymlink != 0 {
		return ErrLink
	}
	return err
}
