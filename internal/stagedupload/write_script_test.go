//go:build !windows

package stagedupload

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A write in the container that fails half way, as on a full disk, leaves the
// earlier file and nothing beside it.
func TestWriteScriptFailureKeepsTheFile(t *testing.T) {
	fence, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(fence, "alex", "a.md")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "cat"), []byte("#!/bin/sh\nprintf half\necho 'cat: write error: No space left on device' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", WriteScript)
	cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"), "DEST="+dest, "FENCE="+fence)
	cmd.Stdin = strings.NewReader("new")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "No space left") {
		t.Errorf("err %v, output %s", err, out)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "original" {
		t.Errorf("the file is %q, %v", got, err)
	}
	if entries, err := os.ReadDir(filepath.Dir(dest)); err != nil || len(entries) != 1 {
		t.Errorf("left beside the file: %v, %v", entries, err)
	}
}
