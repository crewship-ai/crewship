//go:build !windows

package server

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
)

func downloadPlain(t *testing.T, s *Server, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/crews/crewX/files/download?plain=1&path="+url.QueryEscape(key), nil)
	req.SetPathValue("id", "crewX")
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	return rec
}

// A plain download serves the file its path names or nothing: attached files
// must be regular files, not links.
func TestHandleFileDownload_PlainRefusesLinks(t *testing.T) {
	dir := t.TempDir()
	base, err := localfs.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for key, body := range map[string]string{
		"crewX/alex/report.txt":                          "report",
		"crewX/alex/notes.txt":                           "notes",
		"crewX/sam/attachments/chat/a/x.txt":             "private",
		"crews/crewX/shared/a.txt":                       "shared",
		"crews/crewX/shared/.memory/m.md":                "private",
		".staged-uploads/crewX/alex/waiting.txt":         "waiting",
		".staged-uploads/crewX/alex/newer.txt":           "newer",
		"crewX/alex/newer.txt":                           "older",
		".staged-uploads/crewX/alex/target/unlinked.txt": "private",
	} {
		if err := base.Write(context.Background(), key, strings.NewReader(body)); err != nil {
			t.Fatal(key, err)
		}
	}
	link := func(target, name string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	link("../sam/attachments/chat/a/x.txt", "crewX/alex/file.txt")
	link("../sam/attachments", "crewX/alex/folder")
	link("notes.txt", "crewX/alex/own.txt")
	link(".memory/m.md", "crews/crewX/shared/m.md")
	link("target/unlinked.txt", ".staged-uploads/crewX/alex/staged-link.txt")
	if err := os.Link(filepath.Join(dir, "crewX/sam/attachments/chat/a/x.txt"), filepath.Join(dir, "crewX/alex/hard.txt")); err != nil {
		t.Fatal(err)
	}
	ctr := &replayContainer{mockContainer: &mockContainer{}, stdout: "private"}
	s := newContainerFallbackServer(t, base, ctr)

	for key, want := range map[string]string{
		"crewX/alex/report.txt": "report", "shared/a.txt": "shared", "crewX/alex/waiting.txt": "waiting", "crewX/alex/newer.txt": "newer",
	} {
		if rec := downloadPlain(t, s, key); rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", key, rec.Code, rec.Body, want)
		}
	}
	for _, key := range []string{"crewX/alex/file.txt", "crewX/alex/folder/chat/a/x.txt", "crewX/alex/own.txt", "crewX/alex/hard.txt", "shared/m.md", "crewX/alex/staged-link.txt"} {
		if rec := downloadPlain(t, s, key); rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), "private") {
			t.Errorf("%s: %d %q, want 422", key, rec.Code, rec.Body)
		}
	}
	if ctr.execs != 0 {
		t.Errorf("a refused link was read through the container %d times", ctr.execs)
	}
}

// deniedStorage cannot open anything, as for files only the agent may read.
type deniedStorage struct{ provider.StorageProvider }

func (deniedStorage) ReadPlain(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, fs.ErrPermission
}

func TestHandleFileDownload_PlainThroughTheContainer(t *testing.T) {
	t.Parallel()
	base, _ := localfs.New(t.TempDir())
	for _, c := range []struct{ exit, status int }{{0, 200}, {2, 501}, {3, 409}, {4, 404}, {5, 403}, {6, 422}} {
		for _, key := range []string{"shared/a.txt", "crewX/alex/a.txt"} {
			ctr := &replayContainer{mockContainer: &mockContainer{}, stdout: "bytes", exitCode: c.exit}
			rec := downloadPlain(t, newContainerFallbackServer(t, deniedStorage{base}, ctr), key)
			if rec.Code != c.status || (rec.Body.String() == "bytes") != (c.exit == 0) {
				t.Errorf("%s exit %d: %d %q, want %d", key, c.exit, rec.Code, rec.Body, c.status)
			}
			if ctr.execs != 1 || ctr.gotCfg.Cmd[1] != "--crew-file-read-plain" {
				t.Errorf("%s: ran %v", key, ctr.gotCfg.Cmd)
			}
		}
	}
}

// Storage without the strict reader must not fall back to the ordinary one.
func TestHandleFileDownload_PlainNeedsStrictStorage(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	if err := base.Write(context.Background(), "crewX/alex/a.txt", strings.NewReader("bytes")); err != nil {
		t.Fatal(err)
	}
	s := newContainerFallbackServer(t, &permReadStorage{StorageProvider: base}, &replayContainer{mockContainer: &mockContainer{}, stdout: "bytes"})
	if rec := downloadPlain(t, s, "crewX/alex/a.txt"); rec.Code == http.StatusOK {
		t.Fatalf("served without the strict reader: %q", rec.Body)
	}
}

// The caller can tell a file that is too large from a container that is down.
func TestHandleFileDownload_TooLargeForTheContainer(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	ctr := &replayContainer{mockContainer: &mockContainer{}, stdout: strings.Repeat("x", maxCrewFileReadBytes+1)}
	if rec := downloadPlain(t, newContainerFallbackServer(t, deniedStorage{base}, ctr), "shared/a.txt"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too large: %d %.100q", rec.Code, rec.Body)
	}
	ctr = &replayContainer{mockContainer: &mockContainer{}, execErr: io.ErrUnexpectedEOF}
	if rec := downloadPlain(t, newContainerFallbackServer(t, deniedStorage{base}, ctr), "shared/a.txt"); rec.Code != http.StatusConflict {
		t.Fatalf("container down: %d %q", rec.Code, rec.Body)
	}
}
