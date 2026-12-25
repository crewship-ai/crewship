package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func checkAnonymousCall(t *testing.T, stub *clitest.StubServer) clitest.RecordedCall {
	t.Helper()
	calls := stub.Calls()
	if len(calls) != 1 || calls[0].Headers.Get("Authorization") != "" || calls[0].Headers.Get("Cookie") != "" || calls[0].Query != "" {
		t.Fatal("expected one anonymous request without workspace context")
	}
	return calls[0]
}

func TestPublicAccountSetupStatus(t *testing.T) {
	stub := covSetupCli5(t)
	flagFormat = "json"
	stub.OnGet("/api/v1/system/setup-status", clitest.JSONResponse(200, map[string]bool{"needs_bootstrap": false, "allow_signup": true}))
	var err error
	out := covCaptureAll(t, func() { err = systemSetupStatusCmd.RunE(systemSetupStatusCmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	checkAnonymousCall(t, stub)
	var got map[string]bool
	if json.Unmarshal([]byte(out), &got) != nil || len(got) != 2 || got["needs_bootstrap"] || !got["allow_signup"] {
		t.Fatalf("unexpected setup status: %s", out)
	}
}

func TestPublicAccountInitWithoutSecrets(t *testing.T) {
	guardCLIState(t)
	for _, format := range []string{"json", "ndjson", "yaml", "quiet"} {
		t.Run(format, func(t *testing.T) {
			stub := covSetupCli5(t)
			flagFormat = format
			stub.OnPost("/api/v1/bootstrap", clitest.JSONResponse(201, map[string]string{
				"user_id": "u1", "email": "admin@example.test", "workspace_id": "w1", "cli_token": "private-response",
			}))
			code := strings.Repeat("ab", 32)
			path := filepath.Join(t.TempDir(), "bootstrap-token")
			if err := os.WriteFile(path, []byte(code), 0600); err != nil {
				t.Fatal(err)
			}
			for name, value := range map[string]string{"email": "admin@example.test", "name": "Admin", "password-stdin": "true", "setup-token-file": path} {
				covSetFlagCli5(t, initCmd, name, value)
			}
			initCmd.SetIn(strings.NewReader("private-password\n"))
			t.Cleanup(func() { initCmd.SetIn(nil) })
			var err error
			out := covCaptureAll(t, func() { err = initCmd.RunE(initCmd, nil) })
			if err != nil {
				t.Fatal(err)
			}
			checkAnonymousCall(t, stub)
			if strings.Contains(out, "private-") || strings.Contains(out, code) || strings.Contains(out, "cli_token") {
				t.Fatal("setup credentials appeared on an output stream")
			}
			if format == "quiet" {
				if out != "u1\n" {
					t.Fatal("expected just the user ID")
				}
			} else if format == "yaml" {
				if !strings.Contains(out, "workspace_id: w1") {
					t.Fatal("missing YAML workspace ID")
				}
			} else {
				var result map[string]string
				if json.Unmarshal([]byte(out), &result) != nil || len(result) != 3 || result["workspace_id"] != "w1" || result["user_id"] != "u1" {
					t.Fatal("incomplete bootstrap receipt")
				}
			}
		})
	}
}
