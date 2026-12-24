package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func TestPageArtifactFilesAddUploadsLocalFiles(t *testing.T) {
	stub := pageStub(t)
	t.Setenv("CREWSHIP_AGENT_TOKEN", "")
	offer := filepath.Join(t.TempDir(), "price-offer.pdf")
	if err := os.WriteFile(offer, []byte("%PDF-1.7 offer"), 0o600); err != nil {
		t.Fatal(err)
	}
	const route = "/api/v1/pages/garden/artifact/files"
	var sent, kind string
	stub.OnPost(route, func(r *http.Request, body []byte) (int, []byte, string) {
		sent, kind = string(body), r.Header.Get("Content-Type")
		return 200, []byte(`{"version":4,"added":1,"removed":0,"unchanged":false,"replayed":false}`), "application/json"
	})
	run := func(args ...string) error {
		_, err := runParityArtifact(t, newPageArtifactCommand, append([]string{"files", "add", "garden", "--base-version", "3"}, args...)...)
		return err
	}
	if err := run("--upload", "--as", "docs/offer.pdf", offer); err != nil {
		t.Fatal(err)
	}
	change, file := strings.Index(sent, `{"add":[{"path":"docs/offer.pdf"}],"base_version":3}`), strings.Index(sent, "%PDF-1.7 offer")
	if !strings.HasPrefix(kind, "multipart/form-data") || change < 0 || file < change || strings.Contains(sent, filepath.Dir(offer)) {
		t.Fatalf("%s: %s", kind, sent)
	}
	for _, args := range [][]string{{offer}, {"--as", "a.pdf", "--crew", "travel", offer}, {"--upload", "--crew", "travel", offer}, {"--upload", "--as", "a.pdf", offer, offer}, {"--upload", filepath.Dir(offer)}} {
		if run(args...) == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if len(stub.CallsFor("POST", route)) != 1 {
		t.Error("a refused command sent something")
	}
}

func TestPageArtifactFilesDrawingSavesTheNamedPDF(t *testing.T) {
	stub := pageStub(t)
	t.Setenv("CREWSHIP_AGENT_TOKEN", "")
	pdf := []byte("%PDF-1.7 plan")
	sum := sha256.Sum256(pdf)
	digest, state := hex.EncodeToString(sum[:]), "pending"
	const route = "/api/v1/pages/garden/artifact/drawing"
	var asked []string
	stub.OnGet(route, func(r *http.Request, _ []byte) (int, []byte, string) {
		asked = append(asked, r.URL.Query().Get("version")+" "+r.URL.Query().Get("path")+" "+r.URL.Query().Get("pdf"))
		if r.URL.Query().Get("pdf") != "" {
			return 200, pdf, "application/pdf"
		}
		return 200, fmt.Appendf(nil, `{"version":4,"path":"drawings/plan.dxf","state":%q,"pdf":{"sha256":%q,"size":%d,"pages":1}}`, state, digest, len(pdf)), "application/json"
	})
	out := filepath.Join(t.TempDir(), "plan.pdf")
	run := func(args ...string) error {
		_, err := runParityArtifact(t, newPageArtifactCommand, append([]string{"files", "drawing", "garden", "drawings/plan.dxf"}, args...)...)
		return err
	}
	if err := run("--out", out); err == nil || !strings.Contains(err.Error(), "being made") {
		t.Fatalf("a pending drawing: %v", err)
	}
	state, asked = "ready", nil
	if err := run("--out", out); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != string(pdf) || strings.Join(asked, "|") != " drawings/plan.dxf |4 drawings/plan.dxf "+digest {
		t.Fatalf("%q %v, asked %q", got, err, asked)
	}
	if err := run("--version", "4"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWSHIP_AGENT_TOKEN", "run")
	if run("--out", out) == nil {
		t.Error("an agent run saved a file")
	}
}
