//go:build !windows

package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestUploadSpoolUnlinkedBeforeCopy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	body := io.MultiReader(strings.NewReader("private bytes"), spoolCheckReader{t, dir})
	r := httptest.NewRequest(http.MethodPut, "/", body)
	f, n, err := spoolFileSave(httptest.NewRecorder(), r)
	if err != nil {
		t.Fatal(err)
	}
	defer closeUploadSpool(f)
	got, err := io.ReadAll(f)
	if err != nil || string(got) != "private bytes" || int64(len(got)) != n {
		t.Fatalf("spool read failed: %v", err)
	}
	if _, err := os.Stat(f.Name()); !os.IsNotExist(err) {
		t.Fatal("spool still has a directory entry")
	}
}

type spoolCheckReader struct {
	t   *testing.T
	dir string
}

func (r spoolCheckReader) Read([]byte) (int, error) {
	if entries, err := os.ReadDir(r.dir); err != nil || len(entries) != 0 {
		r.t.Fatalf("named files during upload: %v %v", entries, err)
	}
	return 0, io.EOF
}
