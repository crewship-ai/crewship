package craftengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// modulePrefix names the private directories that hold one engine module for
// the workers. os.MkdirTemp appends decimal digits.
const modulePrefix = "crewship-craft-engine-"

// leftoverPrefixes are the module directories a crashed server leaves: the
// engines' own and the one persistent Sheet sessions write (internal/server).
var leftoverPrefixes = []string{modulePrefix, "crewship-sheet-engine-"}

func leftoverName(name string) bool {
	for _, prefix := range leftoverPrefixes {
		if digits, ok := strings.CutPrefix(name, prefix); ok {
			return digits != "" && strings.Trim(digits, "0123456789") == ""
		}
	}
	return false
}

// WriteModule writes an engine module to a new private directory under root
// (the server's temporary directory when empty) and returns the directory and
// the file. A failed write leaves nothing behind. The caller removes the
// directory; FindLeftovers catches the ones a crash left.
func WriteModule(root string, module []byte) (dir, path string, err error) {
	if dir, err = os.MkdirTemp(root, modulePrefix); err != nil {
		return "", "", err
	}
	path = filepath.Join(dir, "engine.wasm")
	if err = os.WriteFile(path, module, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	return dir, path, nil
}

// Leftovers are module directories earlier servers left directly in one
// directory. The list is made once, so what this server creates later is never
// on it: os.MkdirTemp does not reuse a name that still exists, and each listed
// name is removed only once.
type Leftovers struct {
	root  *os.Root
	names []string
}

// FindLeftovers lists the leftovers in dir. Only call it while holding the
// installation lock and before any engine starts: a directory in use looks the
// same. It lists real directories with exactly the names os.MkdirTemp gives them
// and follows no symbolic link, neither dir itself nor anything inside.
func FindLeftovers(dir string) (*Leftovers, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a real directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	list, err := os.ReadDir(dir)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	found := &Leftovers{root: root}
	for _, entry := range list {
		if entry.IsDir() && leftoverName(entry.Name()) {
			found.names = append(found.names, entry.Name())
		}
	}
	return found, nil
}

// Remove deletes the listed directories one by one and says how many. After each
// it rests as long as the removal took, so that the engines being prepared at
// the same time get at least half of the disk. It stops between two directories
// when ctx ends; the next start finds the rest, a half-removed one included.
// Call it once.
func (l *Leftovers) Remove(ctx context.Context) (removed int, err error) {
	defer l.root.Close()
	for _, name := range l.names {
		if ctx.Err() != nil {
			return removed, err
		}
		began := time.Now()
		if rmErr := l.root.RemoveAll(name); rmErr != nil {
			err = errors.Join(err, rmErr)
			continue
		}
		removed++
		select {
		case <-ctx.Done():
		case <-time.After(time.Since(began)):
		}
	}
	return removed, err
}

// Release closes an engine that keeps a module file for its workers, after the
// runs in flight or when ctx ends. Other engines hold only memory.
func Release(ctx context.Context, e Engine) error {
	switch engine := e.(type) {
	case *Fallback:
		return engine.Close(ctx)
	case *Process:
		return engine.Close(ctx)
	}
	return nil
}
