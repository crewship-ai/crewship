package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPageArtifactDataPhotoAddsAndRemoves(t *testing.T) {
	stub := pageStub(t)
	t.Setenv("CREWSHIP_AGENT_TOKEN", "")
	beds := filepath.Join(t.TempDir(), "beds.jpg")
	if err := os.WriteFile(beds, []byte("picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	const route = "/api/v1/pages/garden/artifact/data/diary/2026-12-22/photos"
	sha := strings.Repeat("a", 64)
	var sent, version string
	stub.OnPost(route+"/add", func(r *http.Request, body []byte) (int, []byte, string) {
		sent = string(body)
		return 200, []byte(`{"id":"2026-12-22","version":2}`), "application/json"
	})
	stub.OnDelete(route+"/"+sha, func(r *http.Request, _ []byte) (int, []byte, string) {
		version = r.URL.Query().Get("row_version")
		return 200, []byte(`{"id":"2026-12-22","version":3}`), "application/json"
	})
	run := func(args ...string) error {
		_, err := runParityArtifact(t, newPageArtifactCommand, append([]string{"data", "photo"}, args...)...)
		return err
	}
	if err := run("add", "garden", "diary", "2026-12-22", beds, "--version", "3", "--alt", "New beds"); err != nil {
		t.Fatal(err)
	}
	change, file := strings.Index(sent, `{"alt":"New beds","version":3}`), strings.Index(sent, "picture")
	if change < 0 || file < change || !strings.Contains(sent, `name="file"`) || strings.Contains(sent, filepath.Dir(beds)) {
		t.Fatalf("sent %s", sent)
	}
	if err := run("remove", "garden", "diary", "2026-12-22", sha, "--row-version", "2"); err != nil || version != "2" {
		t.Fatalf("remove %q: %v", version, err)
	}
	if run("add", "garden", "diary", "2026-12-22", beds) == nil || run("remove", "garden", "diary", "2026-12-22", sha) == nil {
		t.Error("ran without a version")
	}
}
