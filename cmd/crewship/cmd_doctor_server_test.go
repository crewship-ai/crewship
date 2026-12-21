//go:build !clionly

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestServerDoctorChecks(t *testing.T) {
	stub := clitest.NewStubServer()
	t.Cleanup(stub.Close)
	covSetupCli8(t, stub.URL())
	stub.OnGet("/api/v1/doctor", clitest.JSONResponse(200, map[string]any{
		"schema": 1,
		"checks": []map[string]any{
			{"code": "RUNTIME_OK", "status": "PASS", "scope": "instance", "name": "container runtime", "message": "answers"},
			{"code": "WORK_NEEDS_RECONCILIATION", "status": "WARN", "scope": "workspace", "name": "work ledger",
				"message": "1 work item(s) lost their runtime\x1b[2J", "next": []string{"crewship work get w1"}},
			{"code": "FUTURE", "status": "SOMETHING", "scope": "workspace", "name": "new", "message": "x"},
		},
	}))

	rows := serverDoctorChecks(context.Background(), newAPIClient())
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].name != "server: container runtime" || rows[0].status != "PASS" || rows[0].code != "RUNTIME_OK" {
		t.Fatalf("row 0 = %+v", rows[0])
	}
	if rows[1].status != "WARN" || len(rows[1].next) != 1 || rows[1].next[0] != "crewship work get w1" || strings.Contains(rows[1].detail, "\x1b") {
		t.Fatalf("row 1 = %+v", rows[1])
	}
	if rows[2].status != "INFO" {
		t.Fatalf("an unknown status was not demoted to INFO: %+v", rows[2])
	}

	// The JSON document carries code and next.
	var buf bytes.Buffer
	if err := emitDoctorJSON(&buf, rows, 0, 1); err != nil {
		t.Fatal(err)
	}
	var doc doctorJSON
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Checks[1].Code != "WORK_NEEDS_RECONCILIATION" || doc.Checks[1].Next[0] != "crewship work get w1" {
		t.Fatalf("json = %+v", doc.Checks[1])
	}
}

// A server that cannot be asked gives one INFO row with the reason, never a
// FAIL.
func TestServerDoctorChecks_Unavailable(t *testing.T) {
	for status, code := range map[int]string{401: "SERVER_NOT_SIGNED_IN", 403: "SERVER_ROLE_REQUIRED", 404: "SERVER_TOO_OLD", 500: "SERVER_ERROR"} {
		stub := clitest.NewStubServer()
		covSetupCli8(t, stub.URL())
		stub.OnGet("/api/v1/doctor", clitest.ErrorResponse(status, "no"))
		rows := serverDoctorChecks(context.Background(), newAPIClient())
		stub.Close()
		if len(rows) != 1 || rows[0].status != "INFO" || rows[0].code != code {
			t.Errorf("%d: rows = %+v", status, rows)
		}
	}
}
