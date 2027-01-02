package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func runInboxScenarioForTest(t *testing.T, version string, args ...string) (string, error) {
	t.Helper()
	if err := inboxScenarioCmd.Flags().Set("version", version); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inboxScenarioCmd.Flags().Set("version", "1") })
	var err error
	out := covCaptureStdoutCli5(t, func() { err = inboxScenarioCmd.RunE(inboxScenarioCmd, args) })
	return out, err
}

func TestInboxScenarioSendsKeyAndVersion(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnPost("/api/v1/demo/scenarios", clitest.JSONResponse(200, map[string]any{"key": "custom", "status": "CREATED", "id": "inb_1"}))

	out, err := runInboxScenarioForTest(t, "2", "custom")
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "custom CREATED inb_1") {
		t.Errorf("output = %q", out)
	}
	calls := stub.CallsFor("POST", "/api/v1/demo/scenarios")
	if len(calls) != 1 {
		t.Fatalf("expected one POST, got %d", len(calls))
	}
	var body map[string]any
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["key"] != "custom" || body["version"] != float64(2) || len(body) != 2 {
		t.Errorf("body = %v", body)
	}
}

func TestInboxScenarioReportsPending(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnPost("/api/v1/demo/scenarios", clitest.JSONResponse(202, map[string]any{"key": "digest", "status": "PENDING", "started": "2026-12-01T10:00:00Z"}))

	out, err := runInboxScenarioForTest(t, "1", "digest")
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "digest PENDING") || !strings.Contains(out, "repeat the same command") {
		t.Errorf("output = %q", out)
	}
}

func TestInboxScenarioSurfacesUnavailableRoute(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnPost("/api/v1/demo/scenarios", clitest.JSONResponse(404, map[string]any{"error": "not found"}))

	if _, err := runInboxScenarioForTest(t, "1", "digest"); err == nil {
		t.Fatal("expected an error for a server without demo scenarios")
	}
}

func TestInboxScenarioRejectsInvalidVersion(t *testing.T) {
	stub := covSetupCli5(t)

	if _, err := runInboxScenarioForTest(t, "0", "digest"); err == nil {
		t.Fatal("expected an error for version 0")
	}
	if n := len(stub.CallsFor("POST", "/api/v1/demo/scenarios")); n != 0 {
		t.Fatalf("expected no request, got %d", n)
	}
}
