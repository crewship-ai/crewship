package main

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func readCLIPage(t *testing.T, cmd *cobra.Command, path string, body any, args ...string) (url.Values, string, string) {
	t.Helper()
	stub := covSetupCli4(t)
	setFormatCov(t, "json")
	stub.OnGet(path, clitest.JSONResponse(200, body))
	var err error
	out, diagnostics := captureDigestStreams(t, func() { err = cmd.RunE(cmd, args) })
	if err != nil {
		t.Fatal(err)
	}
	calls := stub.CallsFor("GET", path)
	if len(calls) != 1 {
		t.Fatalf("expected one GET %s, got %d", path, len(calls))
	}
	q, err := url.ParseQuery(calls[0].Query)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("invalid JSON %q", out)
	}
	return q, out, diagnostics
}

func TestCLIListFields(t *testing.T) {
	t.Run("run JSON is additive", func(t *testing.T) {
		old, extra := provenanceRunBody(), provenanceRunBody()
		added := map[string]string{"mission_id": "m1", "mission_identifier": "ENG-4", "crew_slug": "crew", "pipeline_slug": "build", "pipeline_status": "waiting"}
		for k, v := range added {
			extra[k] = v
		}
		_, out, _ := readCLIPage(t, runListCmd, "/api/v1/runs", map[string]any{"data": []any{old, extra}})
		var rows []map[string]any
		if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 2 {
			t.Fatalf("run array: %s", out)
		}
		for k, v := range added {
			if _, exists := rows[0][k]; exists || rows[1][k] != v {
				t.Errorf("unexpected %s in %s", k, out)
			}
			delete(rows[1], k)
		}
		if !reflect.DeepEqual(rows[0], rows[1]) || rows[0]["id"] != "msg_prov" || rows[0]["exit_code"] != float64(0) || rows[0]["session_id"] != "sess-9f1c" {
			t.Fatalf("changed run fields: %s", out)
		}
	})
	t.Run("run detail", func(t *testing.T) {
		id := "msg_detail"
		body := map[string]string{"id": id, "mission_identifier": "ENG-4", "pipeline_status": "waiting"}
		_, out, _ := readCLIPage(t, runGetCmd, "/api/v1/runs/"+id, body, id)
		var row map[string]any
		if err := json.Unmarshal([]byte(out), &row); err != nil {
			t.Fatal(err)
		}
		for name, value := range body {
			if row[name] != value {
				t.Errorf("%s = %v, want %v", name, row[name], value)
			}
		}
	})
	t.Run("project detail", func(t *testing.T) {
		const ts = "2026-01-01T00:00:00Z"
		id := covMissionIDCli6
		_, out, _ := readCLIPage(t, projectGetCmd, "/api/v1/projects/"+id, map[string]string{"id": id, "updated_at": ts}, id)
		var row map[string]any
		if err := json.Unmarshal([]byte(out), &row); err != nil || row["updated_at"] != ts {
			t.Fatalf("project detail: %s", out)
		}
	})
	t.Run("running agents", func(t *testing.T) {
		setFlagCov(t, runListCmd, "view", "running_agents")
		setFlagCov(t, runListCmd, "limit", "7")
		q, _, _ := readCLIPage(t, runListCmd, "/api/v1/runs", map[string]any{"data": []any{}})
		if q.Get("view") != "running_agents" || q.Get("limit") != "7" || q.Has("page") {
			t.Fatal(q)
		}
	})
	t.Run("completed mission alias", func(t *testing.T) {
		setFlagCov(t, missionListCmd, "status", "COMPLETED")
		q, _, _ := readCLIPage(t, missionListCmd, "/api/v1/missions", []any{})
		if got := q.Get("status"); got != "DONE" {
			t.Fatalf("mission status = %q, want DONE", got)
		}
	})
	t.Run("mission tasks", func(t *testing.T) {
		setFlagCov(t, missionListCmd, "include-tasks", "true")
		setFlagCov(t, missionListCmd, "status", "in_progress")
		q, out, _ := readCLIPage(t, missionListCmd, "/api/v1/missions", []any{map[string]any{"id": "m1", "tasks": []any{map[string]string{"id": "task1"}}}})
		var rows []struct{ Tasks []struct{ ID string } }
		if q.Get("status") != "IN_PROGRESS" || q.Get("include_tasks") != "true" || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 || len(rows[0].Tasks) != 1 || rows[0].Tasks[0].ID != "task1" {
			t.Fatalf("%v %s", q, out)
		}
	})
	t.Run("journal continuation", func(t *testing.T) {
		const until = "2026-01-02T00:00:00Z"
		const cursor = "2026-01-01T00:00:00.000Z|j1"
		setFlagCov(t, journalCmd, "until", until)
		setFlagCov(t, journalCmd, "cursor", cursor)
		setFlagCov(t, journalCmd, "severity", "warn")
		q, out, diag := readCLIPage(t, journalCmd, "/api/v1/journal", map[string]any{"entries": []any{}, "next_cursor": "older|j2"})
		if q.Get("until") != until || q.Get("cursor") != cursor || q.Get("severity") != "warn" || strings.TrimSpace(out) != "[]" || !strings.Contains(diag, `--cursor "older|j2"`) {
			t.Fatalf("%v %q %q", q, out, diag)
		}
	})
	for _, cmd := range []*cobra.Command{mcpRegistryListCmd, mcpRegistrySearchCmd} {
		for _, featured := range []string{"", "true", "false"} {
			t.Run("registry "+cmd.Name()+" featured="+featured, func(t *testing.T) {
				path := "/api/v1/mcp-registry"
				var args []string
				if cmd == mcpRegistrySearchCmd {
					path += "/search"
					args = []string{"R&D"}
				}
				if featured != "" {
					setFlagCov(t, cmd, "featured", featured)
				}
				setFlagCov(t, cmd, "offset", "20")
				setFlagCov(t, cmd, "limit", "10")
				q, _, _ := readCLIPage(t, cmd, path, map[string]any{"servers": []any{}}, args...)
				if q.Get("offset") != "20" || q.Get("limit") != "10" || q.Get("featured") != featured || q.Has("featured") != (featured != "") || (len(args) > 0 && q.Get("q") != args[0]) {
					t.Fatal(q)
				}
			})
		}
	}
	t.Run("project statuses sort and timestamp", func(t *testing.T) {
		const ts = "2026-01-01T00:00:00Z"
		setFlagCov(t, projectListCmd, "status", "planned,in_progress")
		setFlagCov(t, projectListCmd, "sort", "updated_at")
		q, out, _ := readCLIPage(t, projectListCmd, "/api/v1/projects", []any{map[string]string{"id": "p1", "updated_at": ts}})
		var rows []map[string]any
		if q.Get("status") != "planned,in_progress" || q.Get("sort") != "updated_at" || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 || rows[0]["updated_at"] != ts {
			t.Fatalf("%v %s", q, out)
		}
	})
}

func TestCLIFieldConflicts(t *testing.T) {
	for _, tc := range []struct {
		cmd                            *cobra.Command
		flag, value, other, otherValue string
	}{
		{runListCmd, "view", "unknown", "", ""},
		{runListCmd, "view", "running_agents", "page", "1"},
		{runListCmd, "view", "running_agents", "agent", "viktor"},
		{missionListCmd, "include-tasks", "true", "crew", "core"},
		{journalCmd, "cursor", "abc", "follow", "true"},
		{journalCmd, "until", "bad", "", ""},
		{journalCmd, "until", "1h", "follow", "true"},
		{missionListCmd, "status", "unknown", "", ""},
		{projectListCmd, "status", "planned,unknown", "", ""},
		{projectListCmd, "sort", "bad", "", ""},
		{mcpRegistryListCmd, "offset", "-1", "", ""},
	} {
		t.Run(tc.cmd.Name()+"/"+tc.flag+"/"+tc.other, func(t *testing.T) {
			covSetupCli4(t)
			setFlagCov(t, tc.cmd, tc.flag, tc.value)
			if tc.other != "" {
				setFlagCov(t, tc.cmd, tc.other, tc.otherValue)
			}
			err := tc.cmd.RunE(tc.cmd, nil)
			if err == nil || !strings.Contains(err.Error(), "--"+tc.flag) {
				t.Fatalf("unexpected error %v", err)
			}
			var choices []string
			switch {
			case tc.cmd == missionListCmd && tc.flag == "status":
				choices = []string{"PLANNING", "IN_PROGRESS", "REVIEW", "FAILED", "DONE", "CANCELLED", "BACKLOG", "TODO", "DUPLICATE"}
			case tc.cmd == projectListCmd && tc.flag == "status":
				choices = []string{"backlog", "planned", "in_progress", "paused", "completed", "cancelled"}
			case tc.cmd == projectListCmd && tc.flag == "sort":
				choices = []string{"name", "created_at", "updated_at"}
			}
			for _, choice := range choices {
				if !strings.Contains(err.Error(), choice) {
					t.Errorf("missing %s in %v", choice, err)
				}
			}
		})
	}
}

func TestMissionTaskDependencies(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"replace", "t1, t2", `["t1","t2"]`},
		{"clear", "", "[]"},
		{"self", "task1", ""},
		{"blank", "t1, ", ""},
		{"status", "t1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := covSetupCli4(t)
			covStubMissionList(stub)
			path := covMissionPath("/tasks/task1")
			stub.OnPatch(path, clitest.JSONResponse(200, map[string]string{"id": "task1"}))
			setFlagCov(t, missionTaskUpdateCmd, "depends-on", tc.value)
			if tc.name == "status" {
				setFlagCov(t, missionTaskUpdateCmd, "status", "COMPLETED")
			}
			err := missionTaskUpdateCmd.RunE(missionTaskUpdateCmd, []string{covMissionIDCli6, "task1"})
			calls := stub.CallsFor("PATCH", path)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "--depends-on") || len(calls) > 0 {
					t.Fatalf("expected rejection, got %v and %d writes", err, len(calls))
				}
				return
			}
			if err != nil || len(calls) != 1 {
				t.Fatalf("got %v and %d writes", err, len(calls))
			}
			body := covDecodeBody(t, calls[0].Body)
			if len(body) != 1 || body["depends_on"] != tc.want {
				t.Fatalf("PATCH body %v", body)
			}
		})
	}
}
