package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestCrewBuildMachineOutput(t *testing.T) {
	const base = "/api/v1/crews/" + covCrewIDCli5
	for _, tc := range []struct {
		cmd    *cobra.Command
		action string
		format string
		status string
	}{
		{crewProvisionCmd, "provision", "json", "started"},
		{crewRebuildCmd, "rebuild", "json", "started"},
		{crewRebuildCmd, "rebuild", "yaml", "started"},
		{crewProvisionCmd, "provision", "quiet", "started"},
		{crewProvisionCmd, "provision", "json", "completed"},
		{crewRebuildCmd, "rebuild", "json", "failed"},
		{crewProvisionStatusCmd, "status", "ndjson", "completed"},
		{crewProvisionStatusCmd, "status", "quiet", "failed"},
	} {
		t.Run(tc.action+"/"+tc.format+"/"+tc.status, func(t *testing.T) {
			stub := covSetupCli5(t)
			flagFormat = tc.format
			if tc.action == "status" {
				covSetFlagCli5(t, tc.cmd, "watch", "true")
			} else {
				if tc.status == "started" {
					covSetFlagCli5(t, tc.cmd, "no-watch", "true")
				} else {
					covSetFlagCli5(t, tc.cmd, "no-watch", "false")
				}
				stub.OnPost(base+"/"+tc.action, clitest.JSONResponse(202, map[string]string{"status": "started", "message": "Accepted"}))
			}
			var polls atomic.Int32
			stub.OnGet(base+"/provision", func(r *http.Request, body []byte) (int, []byte, string) {
				if polls.Add(1) == 1 && tc.action == "provision" {
					return clitest.JSONResponse(200, map[string]string{"status": "running", "message": "Building"})(r, body)
				}
				snapshot := map[string]any{"status": tc.status, "agents_pending_restart": 2}
				if tc.status == "failed" {
					snapshot["error"] = "Build failed"
				}
				return clitest.JSONResponse(200, snapshot)(r, body)
			})

			var err error
			out := covCaptureAll(t, func() { err = tc.cmd.RunE(tc.cmd, []string{covCrewIDCli5}) })
			if (err != nil) != (tc.status == "failed") {
				t.Fatalf("unexpected result: %v", err)
			}
			if tc.action != "status" && len(stub.CallsFor("POST", base+"/"+tc.action)) != 1 {
				t.Fatal("expected exactly one build request")
			}
			if tc.status == "started" && polls.Load() != 0 {
				t.Fatal("--no-watch polled for status")
			}
			if tc.format == "quiet" {
				want := tc.status
				if want == "started" {
					want = covCrewIDCli5
				}
				if out != want+"\n" {
					t.Fatalf("quiet output: %q", out)
				}
				return
			}
			var got map[string]any
			if tc.format == "yaml" {
				err = yaml.Unmarshal([]byte(out), &got)
			} else {
				err = json.Unmarshal([]byte(out), &got)
			}
			if err != nil || got["status"] != tc.status || strings.Contains(out, "Building") {
				t.Fatalf("expected one %s response: %q (%v)", tc.status, out, err)
			}
			if tc.status == "started" && (got["crew_id"] != covCrewIDCli5 || got["message"] != "Accepted") {
				t.Fatalf("incomplete acknowledgement: %v", got)
			}
			if tc.status == "failed" && got["error"] != "Build failed" {
				t.Fatalf("missing build error: %v", got)
			}
			if tc.status == "completed" && got["agents_pending_restart"] != float64(2) {
				t.Fatalf("missing restart count: %v", got)
			}
		})
	}
}
