package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestParseFilesAddress(t *testing.T) {
	ok := []struct{ in, crew, slug, want string }{
		{"agent:alex/notes/a.md", "c1", "alex", "c1/alex/notes/a.md"},
		{"agent:alex/", "c1", "alex", "c1/alex"},
		{"crew:ops/shared/briefs/b.pdf", "c1", "", "shared/briefs/b.pdf"},
		{"crew:ops/shared", "c1", "", "shared"},
		{"chat:alex/ch1/x/a.pdf", "c1", "alex", "c1/alex/attachments/ch1/x/a.pdf"},
		{"run:alex/r1/out.md", "c1", "alex", "c1/alex/runs/r1/out.md"},
		{"agent:alex/a//b/./c.md", "c1", "alex", "c1/alex/a/b/c.md"},
	}
	for _, c := range ok {
		a, err := parseFilesAddress(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if got := a.contentPath(c.crew, c.slug); got != c.want {
			t.Errorf("%s → %q, want %q", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"alex/a.md", "agent:", "crew:ops/a.md", "agent:alex/../bob/a.md", "run:alex", "disk:/etc/passwd"} {
		if _, err := parseFilesAddress(bad); err == nil {
			t.Errorf("%s parsed; want an error", bad)
		}
	}
	if got := keepBothPath("shared/q1/report.md", 2); got != "shared/q1/report (2).md" {
		t.Errorf("keepBothPath = %q", got)
	}
	if got := keepBothPath("c1/alex/Makefile", 3); got != "c1/alex/Makefile (3)" {
		t.Errorf("keepBothPath without extension = %q", got)
	}
	if got := listSubdir("c1", "c1/alex/notes"); got != "alex/notes" {
		t.Errorf("listSubdir = %q", got)
	}
}

const filesTestAgentID = "cagentfiles0123456789abc"

func filesStub(t *testing.T) *clitest.StubServer {
	t.Helper()
	s := clitest.NewStubServer()
	t.Cleanup(s.Close)
	covSetupCLI(t, s)
	s.OnGet("/api/v1/crews", clitest.JSONResponse(200, []map[string]string{{"id": covCrewIDCli7, "slug": "ops"}}))
	s.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]string{{"id": filesTestAgentID, "slug": "alex"}}))
	s.OnGet("/api/v1/agents/"+filesTestAgentID, clitest.JSONResponse(200, map[string]any{"id": filesTestAgentID, "slug": "alex", "crew_id": covCrewIDCli7}))
	return s
}

func TestFilesCommands_SpeakTheExplorerRoutes(t *testing.T) {
	s := filesStub(t)
	base := "/api/v1/crews/" + covCrewIDCli7 + "/files"
	s.OnPost(base+"/move", clitest.JSONResponse(200, map[string]any{}))
	s.OnPost(base+"/trash", clitest.JSONResponse(200, map[string]any{"id": "t1"}))
	s.OnPost(base+"/trash/t1/restore", clitest.JSONResponse(200, map[string]any{"path": "c1/alex/a.md"}))
	s.OnGet(base, clitest.JSONResponse(200, []map[string]any{{"path": covCrewIDCli7 + "/alex/a.md", "name": "a.md", "size": 3, "actions": []string{"read", "write"}}}))

	// cp from a run into the home: one move call with copy, content paths, an idempotency key.
	if _, err := covCaptureStdoutCli7(t, func() error {
		return filesMoveCmd(true).RunE(filesMoveCmd(true), []string{"run:alex/r1/report.md", "agent:alex/"})
	}); err != nil {
		t.Fatalf("cp: %v", err)
	}
	calls := s.CallsFor("POST", base+"/move")
	if len(calls) != 1 {
		t.Fatalf("move calls = %d", len(calls))
	}
	var body map[string]any
	_ = json.Unmarshal(calls[0].Body, &body)
	if body["from"] != covCrewIDCli7+"/alex/runs/r1/report.md" || body["to"] != covCrewIDCli7+"/alex/report.md" || body["copy"] != true {
		t.Errorf("move body = %v", body)
	}
	if calls[0].Headers.Get("Idempotency-Key") == "" {
		t.Error("no Idempotency-Key on a mutation")
	}

	// rm goes to the trash, restore brings it back.
	if _, err := covCaptureStdoutCli7(t, func() error { return filesRmCmd.RunE(filesRmCmd, []string{"agent:alex/a.md"}) }); err != nil {
		t.Fatalf("rm: %v", err)
	}
	var trashed map[string]any
	_ = json.Unmarshal(s.CallsFor("POST", base+"/trash")[0].Body, &trashed)
	if trashed["path"] != covCrewIDCli7+"/alex/a.md" {
		t.Errorf("trash body = %v", trashed)
	}
	if _, err := covCaptureStdoutCli7(t, func() error { return filesRestoreCmd.RunE(filesRestoreCmd, []string{"agent:alex", "t1"}) }); err != nil {
		t.Fatalf("restore: %v", err)
	}

	// ls lists the agent's home with the actions the server allows.
	covResetFlags(t, filesLsCmd)
	out, err := covCaptureStdoutCli7(t, func() error { return filesLsCmd.RunE(filesLsCmd, []string{"agent:alex/"}) })
	if err != nil || !strings.Contains(out, "a.md") || !strings.Contains(out, "read,write") {
		t.Fatalf("ls: %v %q", err, out)
	}
	if q := s.CallsFor("GET", base)[0].Query; !strings.Contains(q, "subdir=alex") || strings.Contains(q, "path=") {
		t.Errorf("ls query = %q", q)
	}
}

func TestFilesPut_RefusesATakenNameUnlessAsked(t *testing.T) {
	s := filesStub(t)
	save := "/api/v1/crews/" + covCrewIDCli7 + "/files/save"
	taken := map[string]bool{"shared/brief.md": true}
	s.OnPut(save, func(r *http.Request, _ []byte) (int, []byte, string) {
		p := r.URL.Query().Get("path")
		if taken[p] && r.Header.Get("If-None-Match") == "*" {
			return 409, []byte(`{"error":"name_taken"}`), "application/json"
		}
		return 200, []byte(`{}`), "application/json"
	})
	local := filepath.Join(t.TempDir(), "brief.md")
	if err := os.WriteFile(local, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	covResetFlags(t, filesPutCmd)
	_, err := covCaptureStdoutCli7(t, func() error { return filesPutCmd.RunE(filesPutCmd, []string{local, "crew:ops/shared/"}) })
	if err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("put on a taken name: %v", err)
	}

	covResetFlags(t, filesPutCmd)
	_ = filesPutCmd.Flags().Set("keep-both", "true")
	if _, err := covCaptureStdoutCli7(t, func() error { return filesPutCmd.RunE(filesPutCmd, []string{local, "crew:ops/shared/"}) }); err != nil {
		t.Fatalf("keep both: %v", err)
	}
	calls := s.CallsFor("PUT", save)
	if last := calls[len(calls)-1].Query; !strings.Contains(last, "path=shared%2Fbrief+%282%29.md") {
		t.Errorf("keep both saved at %q", last)
	}

	covResetFlags(t, filesPutCmd)
	_ = filesPutCmd.Flags().Set("keep-both", "false")
	_ = filesPutCmd.Flags().Set("replace", "true")
	if _, err := covCaptureStdoutCli7(t, func() error { return filesPutCmd.RunE(filesPutCmd, []string{local, "crew:ops/shared/brief.md"}) }); err != nil {
		t.Fatalf("replace: %v", err)
	}
	calls = s.CallsFor("PUT", save)
	if calls[len(calls)-1].Headers.Get("If-None-Match") != "" {
		t.Error("--replace still sent If-None-Match")
	}
}

func TestFilesPut_UploadsAFolderWithR(t *testing.T) {
	s := filesStub(t)
	save := "/api/v1/crews/" + covCrewIDCli7 + "/files/save"
	s.OnPut(save, clitest.JSONResponse(200, map[string]any{}))
	dir := filepath.Join(t.TempDir(), "podklady")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a.md", "sub/b.csv"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	covResetFlags(t, filesPutCmd)
	if _, err := covCaptureStdoutCli7(t, func() error { return filesPutCmd.RunE(filesPutCmd, []string{dir, "agent:alex/inputs/"}) }); err == nil || !strings.Contains(err.Error(), "-r") {
		t.Fatalf("a folder without -r: %v", err)
	}
	_ = filesPutCmd.Flags().Set("recursive", "true")
	if _, err := covCaptureStdoutCli7(t, func() error { return filesPutCmd.RunE(filesPutCmd, []string{dir, "agent:alex/inputs/"}) }); err != nil {
		t.Fatalf("put -r: %v", err)
	}
	var got []string
	for _, c := range s.CallsFor("PUT", save) {
		got = append(got, c.Query)
	}
	joined := strings.Join(got, " ")
	for _, want := range []string{"path=" + covCrewIDCli7 + "%2Falex%2Finputs%2Fpodklady%2Fa.md", "path=" + covCrewIDCli7 + "%2Falex%2Finputs%2Fpodklady%2Fsub%2Fb.csv"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in %s", want, joined)
		}
	}
}
