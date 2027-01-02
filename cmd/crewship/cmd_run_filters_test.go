package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestRunListFilters(t *testing.T) {
	for _, tc := range []struct {
		flag, value, key, want string
	}{
		{"status", "failed", "status", "FAILED"},
		{"agent", "viktor", "agent_id", covAgentIDCli6},
		{"mission", "ENG-4", "mission_id", "ENG-4"},
		{"trigger", "MANUAL", "trigger", "MANUAL"},
		{"tag", "R&D + QA", "tag", "R&D + QA"},
		{"limit", "100", "limit", "100"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			stub := covSetupCli4(t)
			setFormatCov(t, "json")
			stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]string{
				{"id": covAgentIDCli6, "slug": "viktor"},
			}))
			stub.OnGet("/api/v1/issues/ENG-4", clitest.JSONResponse(200, map[string]string{"id": "mission1", "identifier": "ENG-4"}))
			stub.OnGet("/api/v1/runs", clitest.JSONResponse(200, map[string]any{
				"data": []map[string]string{{"id": "run1"}},
			}))
			covSetFlagCli6(t, runListCmd, "page", "2")
			covSetFlagCli6(t, runListCmd, tc.flag, tc.value)
			out, err := covCaptureStdoutCli4(t, func() error {
				return runListCmd.RunE(runListCmd, nil)
			})
			if err != nil {
				t.Fatal(err)
			}
			calls := stub.CallsFor("GET", "/api/v1/runs")
			if len(calls) != 1 {
				t.Fatalf("got %d run list requests", len(calls))
			}
			q, err := url.ParseQuery(calls[0].Query)
			if err != nil || q.Get(tc.key) != tc.want || q.Get("page") != "2" {
				t.Fatalf("unexpected query %q (%v)", calls[0].Query, err)
			}
			var rows []struct{ ID string }
			if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0].ID != "run1" {
				t.Fatalf("expected JSON run array, got %q", out)
			}
		})
	}
	t.Run("unknown mission", func(t *testing.T) {
		stub := covSetupCli4(t)
		covSetFlagCli6(t, runListCmd, "mission", "ENG-404")
		stub.OnGet("/api/v1/issues/ENG-404", clitest.ErrorResponse(404, "Issue not found"))
		err := runListCmd.RunE(runListCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "ENG-404") || len(stub.CallsFor("GET", "/api/v1/runs")) != 0 {
			t.Fatalf("expected unknown mission error, got %v", err)
		}
	})
	for _, value := range []string{"0", "101"} {
		t.Run("invalid limit "+value, func(t *testing.T) {
			stub := covSetupCli4(t)
			covSetFlagCli6(t, runListCmd, "limit", value)
			if err := runListCmd.RunE(runListCmd, nil); err == nil || !strings.Contains(err.Error(), "--limit") || len(stub.CallsFor("GET", "/api/v1/runs")) != 0 {
				t.Fatalf("expected local limit error, got %v", err)
			}
		})
	}
}
