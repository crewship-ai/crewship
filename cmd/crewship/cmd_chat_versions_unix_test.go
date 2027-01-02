//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestChatRetryUnsafeStatePermissions(t *testing.T) {
	checkChatRetryUnsafeState(t, "permissions", func(path string) error {
		return os.Chmod(filepath.Dir(path), 0755)
	})
}
