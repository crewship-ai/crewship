package database

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sync"
)

// currentCopies says where to read a current database from. See CopyCurrent.
var currentCopies sync.Map

// currentPath is the file to open when a restore reads the current database.
func currentPath(dbPath string) string {
	if name, ok := currentCopies.Load(dbPath); ok {
		return name.(string)
	}
	return dbPath
}

// readCurrent is what to open to read the current database and leave no file
// beside it.
func readCurrent(dbPath string) string {
	return (&url.URL{Scheme: "file", Path: currentPath(dbPath), RawQuery: currentQuery(dbPath)}).String()
}

// currentQuery says how. A connection that may only read cannot remove the -wal
// and -shm files that SQLite makes for it. A database without them was closed,
// so everything is in its one file.
func currentQuery(dbPath string) string {
	if _, left, err := leftFiles(currentPath(dbPath)); err == nil && len(left) == 0 {
		return "mode=ro&immutable=1"
	}
	return "mode=ro&_pragma=busy_timeout(5000)"
}

// leftFiles are the files that a stopped server leaves beside its database only
// when it was killed. SQLite writes them into the database, or removes them, as
// soon as somebody opens it.
func leftFiles(dbPath string) (string, []string, error) {
	real, err := filepath.EvalSymlinks(dbPath) // SQLite puts them beside the real file
	if err != nil {
		return "", nil, err
	}
	var left []string
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		info, err := os.Lstat(real + suffix)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return "", nil, err
		}
		if !info.Mode().IsRegular() {
			return "", nil, fmt.Errorf("%s is not an ordinary file", real+suffix)
		}
		left = append(left, suffix)
	}
	return real, left, nil
}

// UnfinishedFiles reports whether opening the database would change it, because
// a killed server left something beside it.
func UnfinishedFiles(dbPath string) (bool, error) {
	_, left, err := leftFiles(dbPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return len(left) > 0, err
}

// CopyCurrent makes everything in this package that reads the current database
// for a restore read a private copy instead, until the returned function runs.
// A restore that stops then leaves the database, its -wal and its -shm file as
// they were. Without such files reading changes nothing, so there is no copy,
// and an earlier one is not read either: the server can have run since then.
// The caller holds the database.
func CopyCurrent(dbPath string) (func(), error) {
	before, nested := currentCopies.LoadAndDelete(dbPath)
	restore := func() {
		if nested {
			currentCopies.Store(dbPath, before)
		} else {
			currentCopies.Delete(dbPath)
		}
	}
	dir, err := copyCurrent(dbPath)
	if err != nil {
		restore()
		return nil, err
	}
	if dir != "" {
		currentCopies.Store(dbPath, filepath.Join(dir, currentCopyName))
	}
	return func() {
		restore()
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}, nil
}

const currentCopyName = "current.db"

// copyCurrent returns the new folder with the copy, or nothing when the
// database can be read where it is.
func copyCurrent(dbPath string) (string, error) {
	real, left, err := leftFiles(dbPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if len(left) == 0 {
		return "", nil
	}
	need := int64(32 << 20)
	for _, suffix := range append([]string{""}, left...) {
		info, err := os.Stat(real + suffix)
		if err != nil {
			return "", err
		}
		need += info.Size()
	}
	parent := filepath.Dir(dbPath)
	free, err := freeBytes(parent)
	if err != nil {
		return "", fmt.Errorf("read the free space for a copy of the current database: %w", err)
	}
	if free < need {
		return "", fmt.Errorf("not enough free space in %s to read a copy of the current database: %s needed, %s free", parent, megabytes(need), megabytes(free))
	}
	dir, err := os.MkdirTemp(parent, filepath.Base(dbPath)+".reading-*") // 0700
	if err != nil {
		return "", err
	}
	if err := copyDatabaseFiles(real, filepath.Join(dir, currentCopyName)); err != nil {
		return "", errors.Join(fmt.Errorf("copy the current database to read it: %w", err), os.RemoveAll(dir))
	}
	return dir, nil
}

// copyDatabaseFiles copies a database with what is not written into it yet. The
// -shm file is left out: SQLite makes it again from the -wal file.
func copyDatabaseFiles(from, to string) error {
	for _, suffix := range []string{"", "-wal", "-journal"} {
		before, err := os.Lstat(from + suffix)
		if errors.Is(err, fs.ErrNotExist) && suffix != "" {
			continue
		} else if err != nil {
			return err
		}
		if err := copyDatabaseFile(from+suffix, to+suffix); err != nil {
			return err
		}
		after, err := os.Lstat(from + suffix)
		if err != nil {
			return err
		}
		if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
			return fmt.Errorf("%s changed while it was copied, so something still uses it", from+suffix)
		}
	}
	return nil
}

func copyDatabaseFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	return errors.Join(err, target.Sync(), target.Close())
}

// putDatabaseAside copies the current database to a new name. When everything
// can be written into it, the copy is one file. Otherwise the -wal file stays
// beside it under the same name, unchanged, so that both open together.
func putDatabaseAside(dbPath, name string, damaged bool) (path string, err error) {
	aside, err := writeRestoreTemp(filepath.Dir(dbPath), name, nil)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			removeDatabaseFiles(aside)
		}
	}()
	real, left, err := leftFiles(dbPath)
	if err != nil {
		return "", err
	}
	copyAll := func() error {
		removeDatabaseFiles(aside)
		return copyDatabaseFiles(real, aside)
	}
	if err := copyAll(); err != nil {
		return "", err
	}
	if len(left) == 0 || damaged {
		return aside, nil
	}
	if foldWAL(aside) == nil {
		return aside, nil
	}
	return aside, copyAll()
}

func removeDatabaseFiles(path string) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(path + suffix)
	}
}

// errWALInUse means that somebody has the database open.
var errWALInUse = errors.New("something still uses it")

// foldWAL writes what is left in the -wal file into the database. Tests replace
// it.
var foldWAL = func(path string) error {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var busy, pages, moved int
	if err := db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &pages, &moved); err != nil {
		return err
	}
	if busy != 0 {
		return errWALInUse
	}
	if err := db.Close(); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if info, err := os.Lstat(path + suffix); err == nil && suffix == "-wal" && info.Size() > 0 {
			return errWALInUse
		} else if err == nil {
			if err := os.Remove(path + suffix); err != nil {
				return err
			}
		}
	}
	return nil
}
