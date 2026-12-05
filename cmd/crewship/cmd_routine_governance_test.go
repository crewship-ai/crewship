package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
	"github.com/spf13/cobra"
)

// governancePath builds the workspace-scoped governance route the CLI
// posts to for a given slug + verb.
func governancePath(slug, action string) string {
	return fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/%s", covWorkspaceID, slug, action)
}

const reviewedHashCov = "6f1ed002ab5595859014ebf0951522d9a1e3b9d5c1a8f8f6bfa4c7f9e5b1d2c3"

func routinePathCov(slug string) string {
	return fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s", covWorkspaceID, slug)
}

// Security review 4 (sec11 follow-up): approve and enable approve a
// routine's http credential steps only for the definition hash the request
// names. The CLI sends the routine's current hash (read first), or the one
// --definition-hash pins; reject and disable send no body.
func TestRoutineGovernanceSendsReviewedDefinitionHash(t *testing.T) {
	for _, tc := range []struct {
		cmd    *cobra.Command
		action string
		pinned string
		want   string
	}{
		{routineApproveCmd, "approve", "", reviewedHashCov},
		{routineEnableCmd, "enable", "", reviewedHashCov},
		{routineApproveCmd, "approve", strings.ToUpper(strings.Repeat("ab", 32)), strings.Repeat("ab", 32)},
		{routineEnableCmd, "enable", strings.Repeat("cd", 32), strings.Repeat("cd", 32)},
	} {
		t.Run(tc.action+"/"+tc.want[:4], func(t *testing.T) {
			stub := clitest.NewStubServer()
			defer stub.Close()
			setupStubCLICov(t, stub)
			path := governancePath("r1", tc.action)
			stub.OnGet(routinePathCov("r1"), clitest.JSONResponse(200, map[string]any{"slug": "r1", "definition_hash": reviewedHashCov}))
			stub.OnPost(path, clitest.JSONResponse(200, map[string]any{"status": "active", "credential_destinations_approved": true}))
			if err := tc.cmd.Flags().Set("definition-hash", tc.pinned); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tc.cmd.Flags().Set("definition-hash", "") })
			out, err := captureStdoutCov(t, func() error { return tc.cmd.RunE(tc.cmd, []string{"r1"}) })
			if err != nil {
				t.Fatalf("RunE: %v", err)
			}
			calls := stub.CallsFor("POST", path)
			if len(calls) != 1 {
				t.Fatalf("POST calls = %d", len(calls))
			}
			var body map[string]string
			if err := clitest.DecodeJSONBody(calls[0].Body, &body); err != nil || body["expected_definition_hash"] != tc.want {
				t.Fatalf("body %q (%v), want expected_definition_hash %s", calls[0].Body, err, tc.want)
			}
			if !strings.Contains(out, "credential destinations approved for definition "+tc.want) {
				t.Errorf("stdout:\n%s", out)
			}
		})
	}
	for _, c := range []struct {
		cmd    *cobra.Command
		action string
	}{{routineRejectCmd, "reject"}, {routineDisableCmd, "disable"}} {
		stub := clitest.NewStubServer()
		setupStubCLICov(t, stub)
		path := governancePath("r1", c.action)
		stub.OnPost(path, clitest.JSONResponse(200, map[string]any{"status": "x"}))
		if _, err := captureStdoutCov(t, func() error { return c.cmd.RunE(c.cmd, []string{"r1"}) }); err != nil {
			t.Fatalf("%s: %v", c.action, err)
		}
		if calls := stub.CallsFor("POST", path); len(calls) != 1 || len(calls[0].Body) != 0 {
			t.Errorf("%s: calls %+v, want one POST without a body", c.action, calls)
		}
		stub.Close()
	}
}

// A routine the CLI cannot load is not approved blind.
func TestRoutineGovernanceApproveNeedsTheDefinition(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	setupStubCLICov(t, stub)
	stub.OnGet(routinePathCov("gone"), clitest.ErrorResponse(404, "pipeline not found"))
	err := routineApproveCmd.RunE(routineApproveCmd, []string{"gone"})
	if err == nil || !strings.Contains(err.Error(), "review its definition") {
		t.Fatalf("err = %v", err)
	}
	if calls := stub.CallsFor("POST", governancePath("gone", "approve")); len(calls) != 0 {
		t.Errorf("POSTed without a definition: %d calls", len(calls))
	}
}

// TestRoutineGovernanceRunE drives the four maker-checker/airbag verbs
// (approve/reject/disable/enable) through the real cobra commands against
// a clitest stub, asserting each hits POST on the correct path and decodes
// the response. The disable case additionally asserts cancelled_runs is
// parsed and surfaced.
func TestRoutineGovernanceRunE(t *testing.T) {
	cases := []struct {
		name     string
		cmd      *cobra.Command
		action   string
		slug     string
		respBody map[string]any
		wantOut  []string
	}{
		{
			name:     "approve",
			cmd:      routineApproveCmd,
			action:   "approve",
			slug:     "email-fetch",
			respBody: map[string]any{"status": "live"},
			wantOut:  []string{"Routine email-fetch → live"},
		},
		{
			name:     "reject",
			cmd:      routineRejectCmd,
			action:   "reject",
			slug:     "email-fetch",
			respBody: map[string]any{"status": "rejected"},
			wantOut:  []string{"Routine email-fetch → rejected"},
		},
		{
			name:     "disable surfaces cancelled_runs",
			cmd:      routineDisableCmd,
			action:   "disable",
			slug:     "nightly-sweep",
			respBody: map[string]any{"status": "disabled", "cancelled_runs": 3},
			wantOut:  []string{"Routine nightly-sweep → disabled", "cancelled 3 in-flight run(s)"},
		},
		{
			name:     "enable",
			cmd:      routineEnableCmd,
			action:   "enable",
			slug:     "nightly-sweep",
			respBody: map[string]any{"status": "enabled"},
			wantOut:  []string{"Routine nightly-sweep → enabled"},
		},
		{
			// status omitted by server → CLI falls back to the action verb.
			name:     "status fallback to action",
			cmd:      routineApproveCmd,
			action:   "approve",
			slug:     "no-status",
			respBody: map[string]any{},
			wantOut:  []string{"Routine no-status → approve"},
		},
		{
			// cancelled_runs == 0 must NOT print the cancellation line.
			name:     "disable with zero cancelled runs is silent on count",
			cmd:      routineDisableCmd,
			action:   "disable",
			slug:     "idle-routine",
			respBody: map[string]any{"status": "disabled", "cancelled_runs": 0},
			wantOut:  []string{"Routine idle-routine → disabled"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := clitest.NewStubServer()
			defer stub.Close()
			setupStubCLICov(t, stub)
			path := governancePath(tc.slug, tc.action)
			stub.OnPost(path, clitest.JSONResponse(200, tc.respBody))
			stub.OnGet(routinePathCov(tc.slug), clitest.JSONResponse(200, map[string]any{"slug": tc.slug, "definition_hash": reviewedHashCov}))

			out, err := captureStdoutCov(t, func() error {
				return tc.cmd.RunE(tc.cmd, []string{tc.slug})
			})
			if err != nil {
				t.Fatalf("RunE: %v", err)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(out, want) {
					t.Errorf("stdout missing %q; got:\n%s", want, out)
				}
			}
			if tc.name == "disable with zero cancelled runs is silent on count" &&
				strings.Contains(out, "cancelled") {
				t.Errorf("must not print cancellation line when cancelled_runs==0; got:\n%s", out)
			}

			calls := stub.CallsFor("POST", path)
			if len(calls) != 1 {
				t.Fatalf("expected exactly one POST to %s, got %d", path, len(calls))
			}
		})
	}
}

// TestRoutineGovernanceRunE_ServerError pins the error path: a non-2xx
// response from the governance endpoint is surfaced to the caller (this is
// the 409 "awaiting approval"/"disabled" + 403 role-gate behaviour the CLI
// relays via cli.CheckError).
func TestRoutineGovernanceRunE_ServerError(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	setupStubCLICov(t, stub)
	path := governancePath("email-fetch", "approve")
	stub.OnPost(path, clitest.ErrorResponse(403, "requires MANAGER role"))
	stub.OnGet(routinePathCov("email-fetch"), clitest.JSONResponse(200, map[string]any{"definition_hash": reviewedHashCov}))

	err := routineApproveCmd.RunE(routineApproveCmd, []string{"email-fetch"})
	if err == nil || !strings.Contains(err.Error(), "requires MANAGER role") {
		t.Fatalf("want 403 surfaced, got %v", err)
	}
}

// TestRoutineGovernanceRunE_DecodeError covers the malformed-response branch.
func TestRoutineGovernanceRunE_DecodeError(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	setupStubCLICov(t, stub)
	path := governancePath("email-fetch", "disable")
	stub.OnPost(path, clitest.TextResponse(200, "not json"))

	err := routineDisableCmd.RunE(routineDisableCmd, []string{"email-fetch"})
	if err == nil || !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("want decode error, got %v", err)
	}
}

// TestRoutineGovernanceRunE_AuthGates pins requireAuth/requireWorkspace on
// each governance verb.
func TestRoutineGovernanceRunE_AuthGates(t *testing.T) {
	cases := []struct {
		name string
		cmd  *cobra.Command
	}{
		{"approve", routineApproveCmd},
		{"reject", routineRejectCmd},
		{"disable", routineDisableCmd},
		{"enable", routineEnableCmd},
	}
	for _, tc := range cases {
		t.Run(tc.name+" no auth", func(t *testing.T) {
			saveCLIState(t)
			cliCfg = &cli.CLIConfig{}
			if err := tc.cmd.RunE(tc.cmd, []string{"s"}); err == nil ||
				!strings.Contains(err.Error(), "not logged in") {
				t.Fatalf("want not logged in, got %v", err)
			}
		})
		t.Run(tc.name+" no workspace", func(t *testing.T) {
			saveCLIState(t)
			cliCfg = &cli.CLIConfig{Token: "fake-token"}
			flagWorkspace = ""
			t.Setenv("CREWSHIP_WORKSPACE", "")
			if err := tc.cmd.RunE(tc.cmd, []string{"s"}); err == nil ||
				!strings.Contains(err.Error(), "workspace") {
				t.Fatalf("want workspace error, got %v", err)
			}
		})
	}
}

// Security review 5, finding 4: approve and enable print every credential
// destination and the credential each step sends, and go on only with
// --definition-hash, --yes or a confirmation. They send the credentials
// printed, so the approval binds exactly those.
func TestRoutineGovernancePrintsAndConfirmsCredentialDestinations(t *testing.T) {
	dest := map[string]any{"step_id": "call", "url": "https://api.partner.com/v1", "origin": "https://api.partner.com:443",
		"credential_type": "api_key", "credential_id": "cred-vendor", "credential_name": "vendor-key"}
	for _, tc := range []struct {
		name      string
		cmd       *cobra.Command
		action    string
		flag, val string
		confirm   func(string) (bool, error)
		wantPost  bool
	}{
		{"no terminal, no flag", routineApproveCmd, "approve", "", "", func(string) (bool, error) { return false, fmt.Errorf("stdin is not a terminal") }, false},
		{"declined", routineEnableCmd, "enable", "", "", func(string) (bool, error) { return false, nil }, false},
		{"confirmed", routineApproveCmd, "approve", "", "", func(string) (bool, error) { return true, nil }, true},
		{"--yes", routineEnableCmd, "enable", "yes", "true", nil, true},
		// Security review 6, finding 3: a pinned hash pins the definition,
		// not the credentials; alone it still needs the review.
		{"--definition-hash alone", routineApproveCmd, "approve", "definition-hash", reviewedHashCov, func(string) (bool, error) { return false, fmt.Errorf("stdin is not a terminal") }, false},
		{"--credential-ids as printed", routineApproveCmd, "approve", "credential-ids", "cred-vendor", nil, true},
		{"--credential-ids changed since review", routineEnableCmd, "enable", "credential-ids", "cred-old", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := clitest.NewStubServer()
			defer stub.Close()
			setupStubCLICov(t, stub)
			path := governancePath("r1", tc.action)
			stub.OnGet(routinePathCov("r1"), clitest.JSONResponse(200, map[string]any{"slug": "r1", "definition_hash": reviewedHashCov,
				"credential_destinations": []any{dest}}))
			stub.OnPost(path, clitest.JSONResponse(200, map[string]any{"status": "active", "credential_destinations_approved": true}))
			prev := routineApprovalConfirm
			asked := false
			routineApprovalConfirm = func(p string) (bool, error) {
				asked = true
				if tc.confirm == nil {
					t.Fatalf("asked to confirm with %s", tc.flag)
				}
				return tc.confirm(p)
			}
			t.Cleanup(func() { routineApprovalConfirm = prev })
			if tc.flag != "" {
				if err := tc.cmd.Flags().Set(tc.flag, tc.val); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = tc.cmd.Flags().Set(tc.flag, map[string]string{"yes": "false"}[tc.flag]) })
			}
			var stderr strings.Builder
			tc.cmd.SetErr(&stderr)
			t.Cleanup(func() { tc.cmd.SetErr(nil) })
			_, err := captureStdoutCov(t, func() error { return tc.cmd.RunE(tc.cmd, []string{"r1"}) })
			for _, want := range []string{"step call", `"vendor-key"`, "cred-vendor", "https://api.partner.com:443"} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr does not list %q:\n%s", want, stderr.String())
				}
			}
			calls := stub.CallsFor("POST", path)
			if !tc.wantPost {
				if err == nil || len(calls) != 0 || asked != (tc.confirm != nil) {
					t.Fatalf("err = %v, POSTs = %d, asked = %v; want refused before posting", err, len(calls), asked)
				}
				if !strings.Contains(stderr.String(), "--credential-ids cred-vendor") {
					t.Errorf("stderr does not print the ids to pass:\n%s", stderr.String())
				}
				return
			}
			if err != nil || len(calls) != 1 {
				t.Fatalf("err = %v, POSTs = %d", err, len(calls))
			}
			var body struct {
				Hash string   `json:"expected_definition_hash"`
				IDs  []string `json:"expected_credential_ids"`
			}
			if err := clitest.DecodeJSONBody(calls[0].Body, &body); err != nil || body.Hash != reviewedHashCov || len(body.IDs) != 1 || body.IDs[0] != "cred-vendor" {
				t.Fatalf("body %s (%v), want the reviewed hash and the credential printed", calls[0].Body, err)
			}
		})
	}
}
