//go:build !windows

package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// returnsPromptly fails the test instead of hanging the package.
func returnsPromptly(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not return")
	}
}

func makePipe(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A crew can create a named pipe in its shared folder. No server-side reader
// may wait on it for a writer.
func TestSharedFolderReadersRefuseANamedPipe(t *testing.T) {
	t.Run("connected crew file", func(t *testing.T) {
		h, _, _, dir, from, to := covMsgRig(t)
		makePipe(t, filepath.Join(dir, "crews", to, "shared", "report.txt"))
		returnsPromptly(t, func() {
			rr := httptest.NewRecorder()
			h.ReadFile(rr, covMsgReadReq(to, "report.txt", from))
			if rr.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
			}
		})
	})
	t.Run("routine artifact", func(t *testing.T) {
		dir := t.TempDir()
		makePipe(t, filepath.Join(dir, "crews", "c1", "shared", "report.txt"))
		returnsPromptly(t, func() {
			if _, err := readRoutineArtifact(dir, "c1", "/crew/shared/report.txt"); err == nil {
				t.Error("a named pipe was read as an artifact")
			}
		})
	})
	t.Run("issue deliverable", func(t *testing.T) {
		dir := t.TempDir()
		makePipe(t, filepath.Join(dir, "report.txt"))
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		returnsPromptly(t, func() {
			if data, err := readDeclaredDeliverable(root, "report.txt"); data != nil || err != nil {
				t.Errorf("got %d bytes, %v; want the entry skipped", len(data), err)
			}
		})
	})
}

// Links inside the shared folder keep working for the same readers.
func TestSharedFolderReadersFollowALinkInsideTheFolder(t *testing.T) {
	h, _, _, dir, from, to := covMsgRig(t)
	shared := filepath.Join(dir, "crews", to, "shared")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "v2.txt"), []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("v2.txt", filepath.Join(shared, "latest.txt")); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	h.ReadFile(rr, covMsgReadReq(to, "latest.txt", from))
	if rr.Code != http.StatusOK || rr.Body.String() != "body" {
		t.Errorf("connected crew file: %d %q", rr.Code, rr.Body.String())
	}
	if body, err := readRoutineArtifact(dir, to, "/crew/shared/latest.txt"); err != nil || string(body) != "body" {
		t.Errorf("routine artifact: %q, %v", body, err)
	}
}
