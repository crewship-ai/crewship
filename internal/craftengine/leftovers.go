package craftengine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
// directory; RemoveLeftovers catches the ones a crash left.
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

// RemoveLeftovers removes the module directories earlier servers left directly
// in dir and says how many. Only call it while holding the installation lock and
// before any engine starts: a directory in use looks the same. It touches real
// directories with exactly the names os.MkdirTemp gives them and follows no
// symbolic link, neither dir itself nor anything inside.
func RemoveLeftovers(dir string) (int, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("%s is not a real directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	list, err := os.ReadDir(dir)
	removed := 0
	for _, entry := range list {
		if !entry.IsDir() || !leftoverName(entry.Name()) {
			continue
		}
		if rmErr := root.RemoveAll(entry.Name()); rmErr != nil {
			err = errors.Join(err, rmErr)
			continue
		}
		removed++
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
