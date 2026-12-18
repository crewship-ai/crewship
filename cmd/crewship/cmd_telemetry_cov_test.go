//go:build !clionly

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/spf13/cobra"
)

func TestTelemetryLocalTarget(t *testing.T) {
	prev := cliCfg
	cliCfg = &cli.CLIConfig{}
	defer func() { cliCfg = prev }()
	t.Setenv("CREWSHIP_SERVER", "")
	t.Setenv("CREWSHIP_PROFILE", "")
	home := t.TempDir()
	t.Setenv("CREWSHIP_DATA_DIR", home)
	real := filepath.Join(t.TempDir(), "custom.db")
	t.Setenv("DATABASE_URL", "file:"+real)
	t.Setenv("CREWSHIP_SENTRY_DSN", "https://private@customer.example/42")
	decoy := testutil.MigratedDBAt(t, filepath.Join(home, "crewship.db"))
	db := testutil.MigratedDBAt(t, real)
	db.Close()
	for _, action := range []string{"on", "off"} {
		cmd := &cobra.Command{Use: action}
		cmd.SetContext(t.Context())
		if err := setTelemetry(cmd, nil); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		status := &cobra.Command{Use: "status"}
		status.SetContext(t.Context())
		status.SetOut(&out)
		if err := telemetryStatusCmd.RunE(status, nil); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "confirmed") != (action == "on") || !strings.Contains(out.String(), real) || strings.Contains(out.String(), "private") {
			t.Fatal(out.String())
		}
	}
	var count int
	if err := decoy.QueryRow("SELECT COUNT(*) FROM app_settings WHERE key='telemetry_opt_in'").Scan(&count); err != nil || count != 0 {
		t.Fatal("wrote to wrong database", err)
	}
	t.Setenv("CREWSHIP_SERVER", "https://other.example")
	if err := setTelemetry(&cobra.Command{Use: "on"}, nil); err == nil {
		t.Fatal("remote selection ignored")
	}
}

func TestDiagnosticsCLIStatusAndWrites(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	setupStubCLICov(t, stub)
	cliCfg.Workspace = ""
	status := reportingStatus{Consent: "off", Configured: true}
	stub.OnGet(diagnosticsPath, clitest.JSONResponse(200, status))
	stub.OnPut(diagnosticsPath, clitest.JSONResponse(200, status))
	for _, action := range []string{"status", "on", "off"} {
		cmd := &cobra.Command{Use: action}
		cmd.SetContext(t.Context())
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := diagnosticsSetting(cmd, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Reporting active: false") {
			t.Fatal(out.String())
		}
	}
	calls := stub.CallsFor("PUT", diagnosticsPath)
	if len(calls) != 2 {
		t.Fatalf("wrong number of setting changes: %d", len(calls))
	}
	for i, c := range calls {
		var body map[string]bool
		clitest.MustDecodeJSONBody(c.Body, &body)
		if v, ok := body["enabled"]; !ok || v != (i == 0) || len(body) != 1 {
			t.Fatalf("unexpected request %v", body)
		}
	}
	stub.OnPut(diagnosticsPath, clitest.ErrorResponse(403, "forbidden"))
	cmd := &cobra.Command{Use: "on"}
	cmd.SetContext(t.Context())
	if err := diagnosticsSetting(cmd, nil); err == nil {
		t.Fatal("missing server rejection")
	}
}

func TestDiagnosticsCLIExport(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	setupStubCLICov(t, stub)
	const preview = "{\n  \"schema\": 1\n}\n"
	stub.OnGet(diagnosticsPath+"/preview", clitest.JSONResponse(200, map[string]string{"preview": preview}))
	path := filepath.Join(t.TempDir(), "support.json")
	cmd := &cobra.Command{Use: "export"}
	cmd.SetContext(t.Context())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("no\n"))
	if err := diagnosticsPreview(cmd, []string{path}); err == nil {
		t.Fatal("missing confirmation")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("created unconfirmed file")
	}
	out.Reset()
	cmd.SetIn(strings.NewReader("yes\n"))
	if err := diagnosticsPreview(cmd, []string{path}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != preview || out.String() != preview {
		t.Fatal("not the exact preview", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("permissions", err)
	}
	cmd.Flags().String("format", "", "")
	if err := cmd.Flags().Set("format", "yaml"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := diagnosticsPreview(cmd, nil); err != nil || out.String() != "schema: 1\n" {
		t.Fatalf("YAML preview %q, err %v", out.String(), err)
	}
	if saveDiagnostics(path, "other") == nil {
		t.Fatal("overwrote a file")
	}
}
