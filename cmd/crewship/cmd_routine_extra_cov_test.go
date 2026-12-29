package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// ─── pure helpers ───────────────────────────────────────────────────────

func TestMustJSON(t *testing.T) {
	if got := string(mustJSON(map[string]any{"a": 1})); got != `{"a":1}` {
		t.Errorf("mustJSON: got %q", got)
	}
	defer func() {
		if r := recover(); r == nil {
			t.Error("mustJSON should panic on unmarshalable input")
		}
	}()
	mustJSON(make(chan int))
}

func TestTruncIDForCLI(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"short", 10, "short"},
		{"exactly-ten", 11, "exactly-ten"},
		{"abcdefghijklmno", 6, "abcdef…"},
		{"abcd_-xyz", 6, "abcd…"}, // trailing separators trimmed before ellipsis
	}
	for _, tc := range cases {
		if got := truncIDForCLI(tc.in, tc.n); got != tc.want {
			t.Errorf("truncIDForCLI(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

// ─── versions ───────────────────────────────────────────────────────────

func TestRoutineVersionsCmd(t *testing.T) {
	versionsPath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/my-routine/versions"

	t.Run("table with head marker and parent", func(t *testing.T) {
		stub := covStub(t)
		parent := 2
		stub.OnGet(versionsPath, clitest.JSONResponse(200, []pipelineVersionRow{
			{Version: 3, ParentVersion: &parent, DefinitionHash: "abcdef1234567890", AuthorType: "user",
				AuthorID: "u1", ChangeSummary: strings.Repeat("long summary ", 10), CreatedAt: "2026-06-01"},
			{Version: 2, DefinitionHash: "ffff", AuthorType: "agent", AuthorID: "a1", CreatedAt: "2026-05-01"},
		}))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineVersionsCmd.RunE(routineVersionsCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "v3") || !strings.Contains(out, "v2") {
			t.Errorf("version rows missing: %q", out)
		}
		if !strings.Contains(out, "*") {
			t.Errorf("head marker missing: %q", out)
		}
		if !strings.Contains(out, "...") {
			t.Errorf("long summary should be truncated with ...: %q", out)
		}
		if !strings.Contains(out, "—") {
			t.Errorf("missing parent should render as —: %q", out)
		}
	})

	t.Run("head marker follows is_head after rollback", func(t *testing.T) {
		// #996: after a rollback the server marks the rolled-back row as
		// head. The CLI must render "*" on THAT row — not guess the max
		// version (which is what made `routine versions` show the stale
		// pre-rollback HEAD on dev1).
		stub := covStub(t)
		stub.OnGet(versionsPath, clitest.JSONResponse(200, []pipelineVersionRow{
			{Version: 3, DefinitionHash: "cccc", AuthorType: "user", AuthorID: "u1", CreatedAt: "2026-06-01"},
			{Version: 2, DefinitionHash: "bbbb", AuthorType: "agent", AuthorID: "a1", CreatedAt: "2026-05-01", IsHead: true},
			{Version: 1, DefinitionHash: "aaaa", AuthorType: "agent", AuthorID: "a1", CreatedAt: "2026-04-01"},
		}))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineVersionsCmd.RunE(routineVersionsCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "v2":
				if len(fields) < 2 || fields[1] != "*" {
					t.Errorf("v2 must carry the head marker: %q", line)
				}
			case "v3":
				if len(fields) > 1 && fields[1] == "*" {
					t.Errorf("v3 must NOT carry the head marker after rollback: %q", line)
				}
			}
		}
	})

	t.Run("full page with no is_head suppresses the guess", func(t *testing.T) {
		// A full page (server default LIMIT 100) with nothing marked is
		// ambiguous: either an old server (marks nothing) or a new server
		// whose head lives beyond the page. Printing no marker beats
		// confidently marking the wrong row.
		rows := make([]pipelineVersionRow, 100)
		for i := range rows {
			rows[i] = pipelineVersionRow{Version: 200 - i, DefinitionHash: "hhhh", AuthorType: "user", AuthorID: "u1", CreatedAt: "2026-06-01"}
		}
		stub := covStub(t)
		stub.OnGet(versionsPath, clitest.JSONResponse(200, rows))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineVersionsCmd.RunE(routineVersionsCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) > 1 && strings.HasPrefix(fields[0], "v") && fields[1] == "*" {
				t.Errorf("full unmarked page must render no head marker: %q", line)
			}
		}
	})

	t.Run("short page with no is_head falls back to max version", func(t *testing.T) {
		// Old-server compatibility: fewer rows than the page cap and no
		// is_head anywhere → the historical max-version heuristic applies.
		stub := covStub(t)
		stub.OnGet(versionsPath, clitest.JSONResponse(200, []pipelineVersionRow{
			{Version: 2, DefinitionHash: "bbbb", AuthorType: "user", AuthorID: "u1", CreatedAt: "2026-06-01"},
			{Version: 1, DefinitionHash: "aaaa", AuthorType: "user", AuthorID: "u1", CreatedAt: "2026-05-01"},
		}))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineVersionsCmd.RunE(routineVersionsCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		marked := false
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) > 1 && fields[0] == "v2" && fields[1] == "*" {
				marked = true
			}
		}
		if !marked {
			t.Errorf("old-server fallback must mark the max version: %q", out)
		}
	})

	t.Run("empty history", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet(versionsPath, clitest.JSONResponse(200, []pipelineVersionRow{}))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineVersionsCmd.RunE(routineVersionsCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "No version history yet.") {
			t.Errorf("expected empty message: %q", out)
		}
	})

	t.Run("api error", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet(versionsPath, clitest.ErrorResponse(404, "routine not found"))
		err := routineVersionsCmd.RunE(routineVersionsCmd, []string{"my-routine"})
		if err == nil || !strings.Contains(err.Error(), "routine not found") {
			t.Fatalf("expected 404, got %v", err)
		}
	})

	t.Run("not logged in", func(t *testing.T) {
		saveCLIState(t)
		cliCfg = &cli.CLIConfig{}
		if err := routineVersionsCmd.RunE(routineVersionsCmd, []string{"x"}); err == nil {
			t.Fatal("expected auth error")
		}
	})
}

func TestRoutineVersionsShowCmd(t *testing.T) {
	showPath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/my-routine/versions/3"

	t.Run("requires positive version", func(t *testing.T) {
		covStub(t)
		covResetFlags(t, routineVersionsShowCmd)
		err := routineVersionsShowCmd.RunE(routineVersionsShowCmd, []string{"my-routine"})
		if err == nil || !strings.Contains(err.Error(), "--version <n> is required") {
			t.Fatalf("expected version-required error, got %v", err)
		}
	})

	t.Run("pretty prints json", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineVersionsShowCmd)
		stub.OnGet(showPath, clitest.JSONResponse(200, map[string]any{"version": 3, "definition": map[string]any{"steps": []string{"a"}}}))
		covSetFlags(t, routineVersionsShowCmd, map[string]string{"version": "3"})
		out := covCaptureStdoutCli3(t, func() {
			if err := routineVersionsShowCmd.RunE(routineVersionsShowCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, `"version": 3`) || !strings.Contains(out, `"steps"`) {
			t.Errorf("pretty json missing: %q", out)
		}
	})

	// A 200 whose body is not JSON used to be echoed to stdout verbatim, and
	// the command returned nil. Under `-f json` — the format this command's
	// own help tells you to pipe to jq — that puts non-JSON on stdout and
	// exits 0, which is the exact failure the help promises against (#2086).
	// It is now an error, so the exit code says something went wrong and the
	// message says what.
	t.Run("non-json body is an error, not raw bytes on stdout", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineVersionsShowCmd)
		stub.OnGet(showPath, clitest.TextResponse(200, "not json payload"))
		covSetFlags(t, routineVersionsShowCmd, map[string]string{"version": "3"})
		var err error
		out := covCaptureStdoutCli3(t, func() {
			err = routineVersionsShowCmd.RunE(routineVersionsShowCmd, []string{"my-routine"})
		})
		if err == nil {
			t.Fatalf("expected an error for a non-JSON 200; got nil with stdout %q", out)
		}
		if !strings.Contains(err.Error(), "not JSON") {
			t.Errorf("error should name the problem; got %v", err)
		}
		if strings.Contains(out, "not json payload") {
			t.Errorf("the unparseable body must not reach stdout; got %q", out)
		}
	})

	t.Run("api error", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineVersionsShowCmd)
		stub.OnGet(showPath, clitest.ErrorResponse(404, "version not found"))
		covSetFlags(t, routineVersionsShowCmd, map[string]string{"version": "3"})
		err := routineVersionsShowCmd.RunE(routineVersionsShowCmd, []string{"my-routine"})
		if err == nil || !strings.Contains(err.Error(), "version not found") {
			t.Fatalf("expected 404, got %v", err)
		}
	})

	// A number past 53 bits must come back the number the server sent.
	//
	// Routing this command through the formatter meant decoding the body into
	// `any` first, and encoding/json makes every JSON number a float64 on the
	// way in — so re-encoding rounded. A routine definition is the last
	// document that can afford it: a limit or an id inside the DSL coming back
	// subtly different is a definition that no longer matches the hash it was
	// stored under. The bytes are relayed now, not re-encoded.
	t.Run("large integers are not rounded", func(t *testing.T) {
		const exact = "9007199254740993" // 2^53 + 1, the first casualty of float64
		stub := covStub(t)
		covResetFlags(t, routineVersionsShowCmd)
		stub.OnGet(showPath, clitest.TextResponse(200,
			`{"version":3,"definition":{"max_tokens":`+exact+`}}`))
		covSetFlags(t, routineVersionsShowCmd, map[string]string{"version": "3"})

		for _, format := range []string{"json", "yaml", "ndjson"} {
			t.Run(format, func(t *testing.T) {
				setFormatCov(t, format)
				out := covCaptureStdoutCli3(t, func() {
					if err := routineVersionsShowCmd.RunE(routineVersionsShowCmd, []string{"my-routine"}); err != nil {
						t.Errorf("RunE: %v", err)
					}
				})
				if !strings.Contains(out, exact) {
					t.Errorf("-f %s rounded the value: want %s in\n%s", format, exact, out)
				}
			})
		}
	})
}

// ─── active ─────────────────────────────────────────────────────────────

func TestRoutineActiveCmd(t *testing.T) {
	activePath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/runs/active"

	t.Run("empty", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet(activePath, clitest.JSONResponse(200, []any{}))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineActiveCmd.RunE(routineActiveCmd, nil); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "No active runs.") {
			t.Errorf("expected empty message: %q", out)
		}
	})

	t.Run("rows with cancel marker", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet(activePath, clitest.JSONResponse(200, []map[string]any{
			{"run_id": "run-1", "pipeline_slug": "nightly", "concurrency_key": "k1",
				"started_at": "2026-06-01T10:00:00Z", "cancel_requested": true},
			{"run_id": "run-2", "pipeline_slug": "hourly", "started_at": "2026-06-01T11:00:00Z"},
		}))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineActiveCmd.RunE(routineActiveCmd, nil); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "nightly") || !strings.Contains(out, "hourly") {
			t.Errorf("run rows missing: %q", out)
		}
		if !strings.Contains(out, "yes") {
			t.Errorf("cancel_requested marker missing: %q", out)
		}
	})

	t.Run("api error", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet(activePath, clitest.ErrorResponse(500, "scheduler down"))
		if err := routineActiveCmd.RunE(routineActiveCmd, nil); err == nil {
			t.Fatal("expected error")
		}
	})
}

// ─── rollback ───────────────────────────────────────────────────────────

func TestRoutineRollbackCmd(t *testing.T) {
	rollbackPath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/my-routine/rollback"

	t.Run("requires --to", func(t *testing.T) {
		covStub(t)
		covResetFlags(t, routineRollbackCmd)
		err := routineRollbackCmd.RunE(routineRollbackCmd, []string{"my-routine"})
		if err == nil || !strings.Contains(err.Error(), "--to <version> is required") {
			t.Fatalf("expected --to error, got %v", err)
		}
	})

	const base = "/api/v1/workspaces/" + covWSCli3 + "/pipelines/my-routine"
	const definition = `{"steps":[{"id":"call","type":"http","http":{"url":"https://partner.example/v2","credential_ref":{"type":"API_KEY"}}}],"hooks":{"on_failure":{"id":"notify","type":"http","http":{"url":"https://{{ inputs.host }}/alert","credential_ref":{"type":"SECRET"}}}}}`
	t.Run("head outside latest 500 versions", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineRollbackCmd)
		covSetFlags(t, routineRollbackCmd, map[string]string{"to": "501", "yes": "true"})
		// After rolling back to v1, the newest 500 versions contain no HEAD.
		page := make([]pipelineVersionRow, 500)
		for i := range page {
			page[i].Version = 501 - i
		}
		stub.OnGet(base+"/versions", clitest.JSONResponse(200, page))
		stub.OnGet(base, clitest.JSONResponse(200, map[string]any{"head_version": 1, "definition_hash": "first"}))
		stub.OnGet(base+"/versions/1", clitest.JSONResponse(200, pipelineVersionRow{Version: 1, DefinitionHash: "first"}))
		stub.OnGet(base+"/versions/501", clitest.JSONResponse(200, map[string]any{"version": 501, "definition_hash": "last", "definition": json.RawMessage(definition)}))
		unified := "-first\n+last\n"
		stub.OnGet(base+"/diff", func(r *http.Request, body []byte) (int, []byte, string) {
			if q := r.URL.Query(); q.Get("from") != "1" || q.Get("to") != "501" {
				t.Errorf("wrong diff direction: %v", q)
			}
			return clitest.JSONResponse(200, versionDiffRow{FromVersion: 1, ToVersion: 501, FromHash: "first", ToHash: "last", UnifiedDiff: &unified})(r, body)
		})
		preview, err := os.CreateTemp(t.TempDir(), "preview")
		if err != nil {
			t.Fatal(err)
		}
		defer preview.Close()
		routineRollbackCmd.SetErr(preview)
		defer routineRollbackCmd.SetErr(nil)
		stub.OnPost(rollbackPath, func(r *http.Request, body []byte) (int, []byte, string) {
			shown, err := os.ReadFile(preview.Name())
			if err != nil || !strings.Contains(string(shown), "--- my-routine (v1)\n+++ my-routine (v501)\n"+unified) ||
				!strings.Contains(string(shown), "https://partner.example/v2") {
				t.Errorf("missing preview before POST: %q, %v", shown, err)
			}
			if string(body) != `{"target_version":501}` {
				t.Errorf("wrong rollback body: %s", body)
			}
			return clitest.JSONResponse(200, map[string]int{"version": 501})(r, body)
		})
		if err := routineRollbackCmd.RunE(routineRollbackCmd, []string{"my-routine"}); err != nil {
			t.Fatal(err)
		}
		if len(stub.CallsFor("POST", rollbackPath)) != 1 || len(stub.CallsFor("GET", base+"/versions")) != 0 {
			t.Fatal("expected one rollback without listing versions")
		}
	})

	for _, tc := range []struct {
		name                                                                                                                     string
		yes, accept, noTTY, noCredentials, noHead, missingHash, badHead, badTarget, postError, formatting, missingDiff, nullDiff bool
		diffError                                                                                                                int
		wantErr                                                                                                                  string
	}{
		{name: "confirm", accept: true},
		{name: "decline", wantErr: "aborted"},
		{name: "noninteractive", noTTY: true, wantErr: "--yes"},
		{name: "confirm even without credentials", noCredentials: true, wantErr: "aborted"},
		{name: "yes skips only prompt", yes: true},
		{name: "missing head", yes: true, noHead: true, wantErr: "no current version"},
		{name: "missing live hash", yes: true, missingHash: true, wantErr: "no current version"},
		{name: "inconsistent head even for oversized diff", yes: true, badHead: true, diffError: 413, wantErr: "inconsistent current version"},
		{name: "changed target", yes: true, badTarget: true, wantErr: "inconsistent"},
		{name: "formatting", yes: true, formatting: true},
		{name: "missing diff", yes: true, missingDiff: true, wantErr: "missing unified_diff"},
		{name: "null diff", yes: true, nullDiff: true, wantErr: "missing unified_diff"},
		{name: "formatting confirmed", accept: true, formatting: true},
		{name: "oversized", yes: true, diffError: 413},
		{name: "oversized without yes", diffError: 413, wantErr: "preview refused"},
		{name: "busy", yes: true, diffError: 429, wantErr: "preview refused"},
		{name: "api error", yes: true, postError: true, wantErr: "target version missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := covStub(t)
			covResetFlags(t, routineRollbackCmd)
			covSetFlags(t, routineRollbackCmd, map[string]string{"to": "2"})
			if tc.yes {
				covSetFlags(t, routineRollbackCmd, map[string]string{"yes": "true"})
			}
			live := map[string]any{"head_version": 3, "definition_hash": "old"}
			if tc.noHead {
				delete(live, "head_version")
			}
			if tc.missingHash {
				delete(live, "definition_hash")
			}
			if tc.badHead {
				live["definition_hash"] = "changed"
			}
			stub.OnGet(base, clitest.JSONResponse(200, live))
			stub.OnGet(base+"/versions/3", clitest.JSONResponse(200, pipelineVersionRow{Version: 3, DefinitionHash: "old"}))
			if tc.missingDiff {
				stub.OnGet(base+"/diff", clitest.JSONResponse(200, map[string]any{"from_version": 3, "to_version": 2, "from_hash": "old", "to_hash": "new", "identical": false}))
			} else if tc.nullDiff {
				stub.OnGet(base+"/diff", clitest.JSONResponse(200, versionDiffRow{FromVersion: 3, ToVersion: 2, FromHash: "old", ToHash: "new", UnifiedDiff: nil}))
			} else if tc.diffError != 0 {
				stub.OnGet(base+"/diff", clitest.ErrorResponse(tc.diffError, "preview refused"))
			} else {
				unified := "-old\n+new\n"
				if tc.formatting {
					unified = ""
				}
				stub.OnGet(base+"/diff", clitest.JSONResponse(200, versionDiffRow{Slug: "my-routine", FromVersion: 3, ToVersion: 2, FromHash: "old", ToHash: "new", UnifiedDiff: &unified}))
			}
			hash, def := "new", definition
			if tc.badTarget {
				hash = "changed"
			}
			if tc.noCredentials {
				def = `{"steps":[{"id":"plain","type":"wait"}]}`
			}
			stub.OnGet(base+"/versions/2", clitest.JSONResponse(200, map[string]any{"version": 2, "definition_hash": hash, "definition": json.RawMessage(def)}))
			if tc.postError {
				stub.OnPost(rollbackPath, clitest.ErrorResponse(404, "target version missing"))
			} else {
				stub.OnPost(rollbackPath, clitest.JSONResponse(200, map[string]any{"version": 2}))
			}
			var preview strings.Builder
			routineRollbackCmd.SetErr(&preview)
			oldConfirm := routineApprovalConfirm
			t.Cleanup(func() { routineApprovalConfirm = oldConfirm; routineRollbackCmd.SetErr(nil) })
			checkPreview := func() {
				t.Helper()
				want := []string{"(v3)", "(v2)", "-old", "+new"}
				if tc.formatting {
					want = []string{"differ only in formatting"}
				}
				if tc.diffError == 413 {
					want = []string{"Warning", "413", "--yes"}
				}
				if tc.noCredentials {
					want = append(want, "No HTTP credential destinations")
				} else {
					want = append(want, "https://partner.example/v2", "API_KEY", "notify", "a destination a template chooses", "https://{{ inputs.host }}/alert")
				}
				for _, part := range want {
					if !strings.Contains(preview.String(), part) {
						t.Errorf("missing %q in preview %q", part, preview.String())
					}
				}
			}
			prompts := 0
			routineApprovalConfirm = func(prompt string) (bool, error) {
				prompts++
				checkPreview()
				if len(stub.CallsFor("POST", rollbackPath)) != 0 {
					t.Fatal("rollback before confirmation")
				}
				if tc.noTTY {
					return false, errors.New("stdin is not a terminal")
				}
				return tc.accept, nil
			}
			var err error
			out := covCaptureStdoutCli3(t, func() { err = routineRollbackCmd.RunE(routineRollbackCmd, []string{"my-routine"}) })
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("want %q, got %v", tc.wantErr, err)
			}
			wantPrompts := 0
			if !tc.yes && tc.diffError == 0 {
				wantPrompts = 1
			}
			if prompts != wantPrompts {
				t.Errorf("unexpected prompt count %d", prompts)
			}
			calls := stub.CallsFor("POST", rollbackPath)
			if tc.wantErr != "" && !tc.postError {
				if len(calls) != 0 {
					t.Fatal("unexpected rollback")
				}
				return
			}
			checkPreview()
			if !tc.postError && !strings.Contains(out, "Rolled back my-routine to v2.") {
				t.Errorf("rollback message wrong: %q", out)
			}
			if len(calls) != 1 {
				t.Fatalf("expected 1 POST, got %d", len(calls))
			}
			var body map[string]any
			clitest.MustDecodeJSONBody(calls[0].Body, &body)
			if len(body) != 1 || body["target_version"] != float64(2) {
				t.Errorf("unexpected request %v", body)
			}
		})
	}
}

// ─── diff (#1422 item 5) ────────────────────────────────────────────────

func TestRoutineDiffCmd(t *testing.T) {
	diffPath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/my-routine/diff"

	t.Run("requires --from and --to", func(t *testing.T) {
		covStub(t)
		covResetFlags(t, routineDiffCmd)
		err := routineDiffCmd.RunE(routineDiffCmd, []string{"my-routine"})
		if err == nil || !strings.Contains(err.Error(), "--from and --to") {
			t.Fatalf("expected --from/--to error, got %v", err)
		}
	})

	t.Run("happy path prints unified diff", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineDiffCmd)
		stub.OnGet(diffPath, clitest.JSONResponse(200, versionDiffRow{
			Slug: "my-routine", FromVersion: 1, ToVersion: 3,
			FromHash: "h1", ToHash: "h3",
			UnifiedDiff: new("--- v1\n+++ v3\n@@ -1 +1 @@\n-old\n+new\n"),
		}))
		covSetFlags(t, routineDiffCmd, map[string]string{"from": "1", "to": "3"})
		out := covCaptureStdoutCli3(t, func() {
			if err := routineDiffCmd.RunE(routineDiffCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "-old") || !strings.Contains(out, "+new") {
			t.Errorf("diff output missing hunk lines:\n%s", out)
		}
		calls := stub.CallsFor("GET", diffPath)
		if len(calls) != 1 {
			t.Fatalf("expected 1 GET, got %d", len(calls))
		}
		if !strings.Contains(calls[0].Query, "from=1") || !strings.Contains(calls[0].Query, "to=3") {
			t.Errorf("query params = %q", calls[0].Query)
		}
	})

	t.Run("identical versions", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineDiffCmd)
		stub.OnGet(diffPath, clitest.JSONResponse(200, versionDiffRow{
			Slug: "my-routine", FromVersion: 2, ToVersion: 2,
			FromHash: "h2", ToHash: "h2", Identical: true, UnifiedDiff: new(string),
		}))
		covSetFlags(t, routineDiffCmd, map[string]string{"from": "2", "to": "2"})
		out := covCaptureStdoutCli3(t, func() {
			if err := routineDiffCmd.RunE(routineDiffCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "identical") {
			t.Errorf("expected identical message, got:\n%s", out)
		}
	})

	t.Run("api error", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineDiffCmd)
		stub.OnGet(diffPath, clitest.ErrorResponse(404, "to version not found"))
		covSetFlags(t, routineDiffCmd, map[string]string{"from": "1", "to": "99"})
		err := routineDiffCmd.RunE(routineDiffCmd, []string{"my-routine"})
		if err == nil || !strings.Contains(err.Error(), "to version not found") {
			t.Fatalf("expected 404, got %v", err)
		}
	})
}

// ─── export ─────────────────────────────────────────────────────────────

func TestRoutineExportCmd(t *testing.T) {
	exportPath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/my-routine/export"

	t.Run("streams bundle to stdout", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineExportCmd)
		stub.OnGet(exportPath, clitest.TextResponse(200, `{"slug":"my-routine"}`))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineExportCmd.RunE(routineExportCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if out != `{"slug":"my-routine"}` {
			t.Errorf("export output: %q", out)
		}
		calls := stub.CallsFor("GET", exportPath)
		if len(calls) != 1 || strings.Contains(calls[0].Query, "include_history") {
			t.Errorf("include_history must be absent by default: %+v", calls)
		}
	})

	t.Run("include-history query param", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineExportCmd)
		stub.OnGet(exportPath, clitest.TextResponse(200, "{}"))
		covSetFlags(t, routineExportCmd, map[string]string{"include-history": "true"})
		_ = covCaptureStdoutCli3(t, func() {
			if err := routineExportCmd.RunE(routineExportCmd, []string{"my-routine"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		calls := stub.CallsFor("GET", exportPath)
		if len(calls) != 1 || !strings.Contains(calls[0].Query, "include_history=1") {
			t.Errorf("include_history=1 missing: %+v", calls)
		}
	})

	t.Run("api error", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, routineExportCmd)
		stub.OnGet(exportPath, clitest.ErrorResponse(404, "routine not found"))
		err := routineExportCmd.RunE(routineExportCmd, []string{"my-routine"})
		if err == nil || !strings.Contains(err.Error(), "routine not found") {
			t.Fatalf("expected 404, got %v", err)
		}
	})
}

// ─── import ─────────────────────────────────────────────────────────────

func TestRoutineImportCmd(t *testing.T) {
	importPath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/import"
	bundle := `{"slug":"imported","definition":{}}`

	// --crew is now required (the author crew that owns the imported routine).
	// A CUID-shaped value resolves without an extra /crews lookup.
	const crewCUID = "cimportcrew00000000000000"
	if err := routineImportCmd.Flags().Set("crew", crewCUID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = routineImportCmd.Flags().Set("crew", "")
		routineImportCmd.Flags().Lookup("crew").Changed = false
	})

	t.Run("from file", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(importPath, clitest.JSONResponse(200, map[string]string{"slug": "imported", "id": "p1"}))
		file := filepath.Join(t.TempDir(), "bundle.json")
		if err := os.WriteFile(file, []byte(bundle), 0o644); err != nil {
			t.Fatal(err)
		}
		out := covCaptureStdoutCli3(t, func() {
			if err := routineImportCmd.RunE(routineImportCmd, []string{file}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, `Imported routine "imported" (id=p1).`) {
			t.Errorf("import message wrong: %q", out)
		}
		// Body is re-encoded with the author crew stamped in (no longer
		// verbatim). It must carry both the original slug and author_crew_id.
		calls := stub.CallsFor("POST", importPath)
		if len(calls) != 1 {
			t.Fatalf("expected 1 import POST, got %d", len(calls))
		}
		body := string(calls[0].Body)
		if !strings.Contains(body, `"slug":"imported"`) || !strings.Contains(body, `"author_crew_id":"`+crewCUID+`"`) {
			t.Errorf("import body missing slug or author_crew_id: %s", body)
		}
	})

	t.Run("from stdin", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(importPath, clitest.JSONResponse(200, map[string]string{"slug": "imported", "id": "p2"}))
		covWithStdin(t, bundle)
		out := covCaptureStdoutCli3(t, func() {
			if err := routineImportCmd.RunE(routineImportCmd, nil); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "p2") {
			t.Errorf("import message wrong: %q", out)
		}
	})

	t.Run("empty stdin", func(t *testing.T) {
		covStub(t)
		covWithStdin(t, "")
		err := routineImportCmd.RunE(routineImportCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "empty bundle") {
			t.Fatalf("expected empty-bundle error, got %v", err)
		}
	})

	t.Run("invalid json rejected locally", func(t *testing.T) {
		stub := covStub(t)
		covWithStdin(t, "{not json")
		err := routineImportCmd.RunE(routineImportCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "bundle is not valid JSON") {
			t.Fatalf("expected invalid-json error, got %v", err)
		}
		if len(stub.Calls()) != 0 {
			t.Error("invalid bundle must not reach the server")
		}
	})

	t.Run("missing file", func(t *testing.T) {
		covStub(t)
		err := routineImportCmd.RunE(routineImportCmd, []string{filepath.Join(t.TempDir(), "ghost.json")})
		if err == nil || !strings.Contains(err.Error(), "read bundle file") {
			t.Fatalf("expected read error, got %v", err)
		}
	})

	t.Run("response without slug prints raw body", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(importPath, clitest.JSONResponse(200, map[string]int{"imported_count": 2}))
		covWithStdin(t, bundle)
		out := covCaptureStdoutCli3(t, func() {
			if err := routineImportCmd.RunE(routineImportCmd, nil); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "imported_count") {
			t.Errorf("raw body missing: %q", out)
		}
	})

	t.Run("server error", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(importPath, clitest.ErrorResponse(422, "bundle schema invalid"))
		covWithStdin(t, bundle)
		err := routineImportCmd.RunE(routineImportCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "bundle schema invalid") {
			t.Fatalf("expected 422, got %v", err)
		}
	})
}

// ─── cancel ─────────────────────────────────────────────────────────────

func TestRoutineCancelCmd(t *testing.T) {
	cancelPath := "/api/v1/workspaces/" + covWSCli3 + "/pipelines/runs/run-1/cancel"

	t.Run("happy", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(cancelPath, clitest.JSONResponse(200, map[string]string{"status": "cancelling"}))
		out := covCaptureStdoutCli3(t, func() {
			if err := routineCancelCmd.RunE(routineCancelCmd, []string{"run-1"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "Cancellation signaled for run run-1.") {
			t.Errorf("cancel message wrong: %q", out)
		}
		if len(stub.CallsFor("POST", cancelPath)) != 1 {
			t.Error("expected 1 cancel POST")
		}
	})

	t.Run("already finished returns 409", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(cancelPath, clitest.ErrorResponse(409, "run already completed"))
		err := routineCancelCmd.RunE(routineCancelCmd, []string{"run-1"})
		if err == nil || !strings.Contains(err.Error(), "run already completed") {
			t.Fatalf("expected 409, got %v", err)
		}
	})
}
