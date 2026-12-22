package safepath

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrLink reports a path that goes through a symbolic link, or a file that
// also has another name (a hard link).
var ErrLink = errors.New("path is a link")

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
	if !filepath.IsLocal(name) {
		return nil, fmt.Errorf("path is not local: %w", fs.ErrInvalid)
	}
	parts := strings.Split(filepath.Clean(name), string(filepath.Separator))
	dir := root
	defer func() {
		if dir != root {
			_ = dir.Close()
		}
	}()
	for _, part := range parts[:len(parts)-1] {
		next, err := dir.OpenRoot(part)
		if err != nil {
			return nil, plainOpenError(dir, part, err)
		}
		opened, err := next.Stat(".")
		if err == nil {
			err = checkPlainEntry(dir, part, opened)
		}
		if err != nil {
			_ = next.Close()
			return nil, err
		}
		if dir != root {
			_ = dir.Close()
		}
		dir = next
	}
	leaf := parts[len(parts)-1]
	file, err := dir.OpenFile(leaf, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, plainOpenError(dir, leaf, err)
	}
	info, err := file.Stat()
	if err == nil {
		err = checkPlainEntry(dir, leaf, info)
	}
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err == nil {
		err = checkSingleName(file, info)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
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
