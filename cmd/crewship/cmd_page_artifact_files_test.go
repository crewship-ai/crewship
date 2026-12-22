package main

import (
	"net/http"
	"testing"
	"time"
)

// The server answers an import when it has copied the files, which can take
// longer than the ordinary limit of a request.
func TestPageArtifactFilesAddWaitsForTheCopy(t *testing.T) {
	stub := pageStub(t)
	t.Setenv("CREWSHIP_AGENT_TOKEN", "")
	t.Setenv("CREWSHIP_HTTP_TIMEOUT", "1")
	stub.OnGet("/api/v1/crews", func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`[{"id":"crew-1","slug":"travel"}]`), "application/json"
	})
	const route = "/api/v1/pages/demo/artifact/files"
	stub.OnPost(route, func(*http.Request, []byte) (int, []byte, string) {
		time.Sleep(1500 * time.Millisecond)
		return 200, []byte(`{"version":4,"added":["a.jpg"],"removed":[],"unchanged":[]}`), "application/json"
	})
	if _, err := runParityArtifact(t, newPageArtifactCommand, "files", "add", "demo", "--base-version", "3", "--crew", "travel", "shared/a.jpg"); err != nil {
		t.Fatal(err)
	}
	if len(stub.CallsFor("POST", route)) != 1 {
		t.Fatal("the import was not sent once")
	}
}
