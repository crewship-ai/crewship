package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestChatInspectionCommands(t *testing.T) {
	for _, tc := range []struct {
		cmd                 func() *cobra.Command
		args                []string
		path, query, answer string
	}{
		{newChatArtifactRefsCommand, []string{"c1", "--cursor", "a/+==", "--limit", "7"}, "artifact-refs", "cursor=a%2F%2B%3D%3D&limit=7", `{"next_cursor":"abc"}`},
		{newChatRunAuditCommand, []string{"c1", "r1", "--sheet-only"}, "runs/r1/audit", "sheet_only=1", `{"status":"archived"}`},
		{newChatNetworkRequestsCommand, []string{"c1"}, "network-requests", "", `[{"state":"pending_approval"}]`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("workspace_id") == "" || r.Header.Get("Authorization") == "" {
					t.Error("missing identity or workspace")
				}
				q.Del("workspace_id")
				if r.Method != "GET" || r.URL.Path != "/api/v1/chats/c1/"+tc.path || q.Encode() != tc.query {
					t.Errorf("request %s %s", r.Method, r.URL)
				}
				io.WriteString(w, tc.answer)
			})
			cmd := tc.cmd()
			cmd.SetArgs(tc.args)
			out := covCaptureStdoutCli3(t, func() {
				if err := cmd.Execute(); err != nil {
					t.Error(err)
				}
			})
			if strings.Join(strings.Fields(out), "") != tc.answer {
				t.Errorf("response %s", out)
			}
		})
	}
}

func TestChatRunAuditOutput(t *testing.T) {
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"status":"archived","events":[{"value":9007199254740993}]}`)
	})
	for _, format := range []string{"quiet", "json", "yaml", "ndjson"} {
		flagFormat = format
		cmd := newChatRunAuditCommand()
		cmd.SetArgs([]string{"c1", "r1"})
		var out strings.Builder
		cmd.SetOut(&out)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if format == "quiet" {
			if out.String() != "archived\n" {
				t.Errorf("unexpected quiet output %q", out.String())
			}
		} else if !strings.Contains(out.String(), "9007199254740993") {
			t.Errorf("%s lost event data: %s", format, out.String())
		}
	}
}

func TestCrewSharedFilesCommands(t *testing.T) {
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/crews":
			io.WriteString(w, `[{"id":"crew1","slug":"ops"}]`)
		case "GET /api/v1/crews/crew1/shared-files":
			io.WriteString(w, `{"files":[{"id":"a1"}]}`)
		case "GET /api/v1/crews/crew1/shared-files/a1":
			io.WriteString(w, "workbook bytes")
		case "POST /api/v1/crews/crew1/shared-files/a1/document":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"page_id":"p1","token":"private","session_id":"private"}`)
		case "GET /api/v1/crews/crew1/shared-files/missing":
			http.Error(w, "unavailable", http.StatusNotFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	})
	path := filepath.Join(t.TempDir(), "file.xlsx")
	run := func(wantErr bool, args ...string) string {
		t.Helper()
		cmd := newCrewSharedFilesCommand()
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		return covCaptureStdoutCli3(t, func() {
			if err := cmd.Execute(); (err != nil) != wantErr {
				t.Errorf("%v: %v", args, err)
			}
		})
	}
	if out := run(false, "list", "ops"); !strings.Contains(out, "a1") {
		t.Error(out)
	}
	run(false, "get", "ops", "a1", "--output", path)
	run(true, "get", "ops", "missing", "--output", path)
	if body, err := os.ReadFile(path); err != nil || string(body) != "workbook bytes" {
		t.Fatalf("download: %q, %v", body, err)
	}
	if out := run(false, "document", "ops", "a1", "--yes"); !strings.Contains(out, "p1") || strings.Contains(out, "private") {
		t.Errorf("unexpected document result %s", out)
	}
}

func TestChatAndSharedFileValidation(t *testing.T) {
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) })
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{newChatRunAuditCommand(), []string{"id", ".."}},
		{newChatArtifactRefsCommand(), []string{"id", "--limit", "101"}},
		{newChatNetworkRequestsCommand(), []string{"x/y"}},
		{newCrewSharedFilesCommand(), []string{"document", "crew", "file"}},
		{newCrewSharedFilesCommand(), []string{"get", "crew", "file"}},
		{newCrewSharedFilesCommand(), []string{"document", "crew", "..", "--yes"}},
	} {
		tc.cmd.SetArgs(tc.args)
		tc.cmd.SilenceUsage, tc.cmd.SilenceErrors = true, true
		if err := tc.cmd.Execute(); err == nil {
			t.Errorf("expected error for %v", tc.args)
		}
	}
}

func TestChatContentRequest(t *testing.T) {
	s := pageStub(t)
	const path = "/api/v1/agents/a1/chats/c1/content-requests/q1"
	s.OnGet(path, func(r *http.Request, _ []byte) (int, []byte, string) {
		if r.URL.Query().Get("workspace_id") != covWSCli3 || r.Header.Get("Authorization") == "" {
			t.Error("missing identity or workspace")
		}
		return 200, []byte(`{"state":"pending","pages":[{"id":"garden","collections":[{"collection":"trees"}]}]}`), "application/json"
	})
	out, err := runPageCLI(t, "", "chat", "content-request", "a1", "c1", "q1")
	if err != nil || !strings.Contains(out, "pending") || !strings.Contains(out, "trees") || len(s.CallsFor("GET", path)) != 1 {
		t.Fatalf("request: %q, %v", out, err)
	}
	if _, err := runPageCLI(t, "", "chat", "content-request", "a1", "..", "q1"); err == nil {
		t.Fatal("accepted invalid chat ID")
	}
}
