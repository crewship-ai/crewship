package main

import (
	"path/filepath"
	"testing"
)

// seedStateTempDir is t.TempDir with symlinks resolved. The seed's private
// state refuses a path through a symlink, and macOS places temporary
// directories under /var, a symlink to /private/var.
func seedStateTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
