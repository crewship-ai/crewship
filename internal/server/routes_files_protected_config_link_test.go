package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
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
	if rec := downloadCrewFile(s, crewID, crewID+"/riley/copy.txt"); rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestHandleFileDownload_StillServesAnOrdinaryFileThroughALink(t *testing.T) {
	s, dir := newFileServer(t)
	const crewID, slug = "crew-link-3", "riley"
	seedCrewOutputFile(t, dir, crewID, slug, "report.md", "the deliverable")
	if err := os.Symlink("report.md", filepath.Join(dir, crewID, slug, "latest.md")); err != nil {
		t.Fatal(err)
	}
	rec := downloadCrewFile(s, crewID, crewID+"/"+slug+"/latest.md")
	if rec.Code != http.StatusOK || rec.Body.String() != "the deliverable" {
		t.Fatalf("status = %d body = %q, want the file", rec.Code, rec.Body.String())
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
