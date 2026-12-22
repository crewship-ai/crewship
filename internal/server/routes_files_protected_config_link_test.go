package server

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
)

// A symbolic or hard link inside the crew can name a protected file under
// another name, so the refusal has to follow the file that is actually opened,
// not the request path.
func TestHandleFileDownload_RefusesProtectedConfigReachedThroughALink(t *testing.T) {
	s, dir := newFileServer(t)
	const crewID, slug = "crew-link-1", "riley"

	for _, rel := range protectedConfigRelPaths {
		t.Run(rel, func(t *testing.T) {
			seedCrewOutputFile(t, dir, crewID, slug, rel, "PLACEHOLDER-CONTENT")
			link := filepath.Join(dir, crewID, slug, "notes-"+strings.NewReplacer("/", "-", ".", "_").Replace(rel)+".txt")
			if err := os.Symlink(filepath.Join(filepath.Dir(link), rel), link); err != nil {
				t.Fatal(err)
			}
			rec := downloadCrewFile(s, crewID, crewID+"/"+slug+"/"+filepath.Base(link))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body=%s", rec.Code, rec.Body.String())
			}
			if rec.Body.String() == "PLACEHOLDER-CONTENT" {
				t.Fatal("protected content was served through a link")
			}
		})
	}
}

func TestHandleFileDownload_RefusesProtectedConfigOfAnotherAgentThroughALink(t *testing.T) {
	s, dir := newFileServer(t)
	const crewID = "crew-link-2"
	seedCrewOutputFile(t, dir, crewID, "other", ".mcp.json", "PLACEHOLDER-CONTENT")
	seedCrewOutputFile(t, dir, crewID, "riley", "report.md", "report")
	link := filepath.Join(dir, crewID, "riley", "copy.txt")
	if err := os.Symlink("../other/.mcp.json", link); err != nil {
		t.Fatal(err)
	}
	if rec := downloadCrewFile(s, crewID, crewID+"/riley/copy.txt"); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
}

// A link is answered with the name of its target and no content. The API asks
// for the target by that name once it has decided the caller may read it.
func TestHandleFileDownload_NamesTheTargetOfALink(t *testing.T) {
	s, dir := newFileServer(t)
	const crewID, slug = "crew-link-3", "riley"
	seedCrewOutputFile(t, dir, crewID, slug, "report.md", "the deliverable")
	if err := os.Symlink("report.md", filepath.Join(dir, crewID, slug, "latest.md")); err != nil {
		t.Fatal(err)
	}
	rec := downloadCrewFile(s, crewID, crewID+"/"+slug+"/latest.md")
	if rec.Code != http.StatusUnprocessableEntity || strings.Contains(rec.Body.String(), "the deliverable") {
		t.Fatalf("status = %d body = %q, want 422 without the content", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="latest.md"` {
		t.Errorf("Content-Disposition = %q", cd)
	}
	target, err := url.PathUnescape(rec.Header().Get(linkTargetHeader))
	if err != nil || target != crewID+"/"+slug+"/report.md" {
		t.Fatalf("target = %q, %v", target, err)
	}
	if rec := downloadCrewFile(s, crewID, target); rec.Code != http.StatusOK || rec.Body.String() != "the deliverable" {
		t.Fatalf("the target: status = %d body = %q", rec.Code, rec.Body.String())
	}
	plain := downloadCrewFile(s, crewID, crewID+"/"+slug+"/latest.md&plain=1")
	if plain.Code != http.StatusUnprocessableEntity || plain.Header().Get(linkTargetHeader) != "" {
		t.Errorf("plain: %d, names %q", plain.Code, plain.Header().Get(linkTargetHeader))
	}
}

// deniedDirect cannot open anything, as for files only the agent may read.
type deniedDirect struct{ provider.StorageProvider }

func (deniedDirect) ReadDirect(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, fs.ErrPermission
}

func TestHandleFileDownload_NamesTheTargetFoundInTheContainer(t *testing.T) {
	base, _ := localfs.New(t.TempDir())
	for _, c := range []struct{ asked, printed, target string }{
		{"crewX/alex/latest.md", "alex/runs/r 1/out.md", "crewX/alex/runs/r 1/out.md"},
		{"shared/latest.md", "docs/a.md", "crews/crewX/shared/docs/a.md"},
		{"crewX/alex/latest.md", "", ""},
		{"crewX/alex/latest.md", "../other/x", ""},
		{"shared/latest.md", "/etc/hosts", ""},
	} {
		ctr := &replayContainer{mockContainer: &mockContainer{}, stdout: c.printed, exitCode: 6}
		rec := downloadCrewFile(newContainerFallbackServer(t, deniedDirect{base}, ctr), "crewX", c.asked)
		target, _ := url.PathUnescape(rec.Header().Get(linkTargetHeader))
		if rec.Code != http.StatusUnprocessableEntity || target != c.target {
			t.Errorf("%s, printed %q: %d, target %q, want %q", c.asked, c.printed, rec.Code, target, c.target)
		}
	}
}

func TestHandleFileDownload_RefusesProtectedConfigThroughAHardLink(t *testing.T) {
	s, dir := newFileServer(t)
	const crewID = "crew-link-4"
	seedCrewOutputFile(t, dir, crewID, "riley", ".codex/auth.json", "PLACEHOLDER-CONTENT")
	if err := os.Link(filepath.Join(dir, crewID, "riley", ".codex", "auth.json"), filepath.Join(dir, crewID, "riley", "notes.txt")); err != nil {
		t.Fatal(err)
	}
	rec := downloadCrewFile(s, crewID, crewID+"/riley/notes.txt")
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "PLACEHOLDER-CONTENT") {
		t.Fatalf("status = %d body = %q, want 403 without the content", rec.Code, rec.Body.String())
	}
}
