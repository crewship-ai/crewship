package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

const covStepRunPath = "/api/v1/workspaces/" + covWorkspaceIDCli10 + "/pipelines/parse-invoice/step_run"

func TestParseInputFixture(t *testing.T) {
	// Inline JSON object.
	m, err := parseInputFixture(`{"name":"a.pdf","n":3}`)
	if err != nil {
		t.Fatalf("inline: %v", err)
	}
	if m["name"] != "a.pdf" {
		t.Errorf("inline parse wrong: %+v", m)
	}
	// Empty is allowed (nil map, no error).
	if m2, err := parseInputFixture("  "); err != nil || m2 != nil {
		t.Errorf("empty spec: got %+v, %v", m2, err)
	}
	// @file.
	dir := t.TempDir()
	fp := filepath.Join(dir, "fx.json")
	if err := os.WriteFile(fp, []byte(`{"k":"v"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if m3, err := parseInputFixture("@" + fp); err != nil || m3["k"] != "v" {
		t.Errorf("@file: got %+v, %v", m3, err)
	}
	// Missing file → error.
	if _, err := parseInputFixture("@/no/such/file.json"); err == nil {
		t.Error("expected error for missing fixture file")
	}
	// Non-object JSON → error.
	if _, err := parseInputFixture(`[1,2,3]`); err == nil {
		t.Error("expected error for non-object fixture")
	}
	// Garbage → error.
	if _, err := parseInputFixture(`{not json`); err == nil {
		t.Error("expected error for invalid JSON")
	}
}

func TestParseOutputsFixture(t *testing.T) {
	// Inline object: string value verbatim, object value stringified to JSON.
	m, err := parseOutputsFixture(`{"parse":"raw text","verify":{"ok":true}}`)
	if err != nil {
		t.Fatalf("inline: %v", err)
	}
	if m["parse"] != "raw text" {
		t.Errorf("string value not verbatim: %q", m["parse"])
	}
	if m["verify"] != `{"ok":true}` {
		t.Errorf("object value not stringified: %q", m["verify"])
	}
	// Empty → nil, no error.
	if m2, err := parseOutputsFixture(""); err != nil || m2 != nil {
		t.Errorf("empty: got %+v, %v", m2, err)
	}
	// @file.
	dir := t.TempDir()
	fp := filepath.Join(dir, "out.json")
	if err := os.WriteFile(fp, []byte(`{"parse":"from file"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if m3, err := parseOutputsFixture("@" + fp); err != nil || m3["parse"] != "from file" {
		t.Errorf("@file: got %+v, %v", m3, err)
	}
	// Non-object JSON → error.
	if _, err := parseOutputsFixture(`["a","b"]`); err == nil {
		t.Error("expected error for non-object outputs fixture")
	}
	// Missing file → error.
	if _, err := parseOutputsFixture("@/no/such/outputs.json"); err == nil {
		t.Error("expected error for missing outputs file")
	}
}

func TestRoutineStepRunRunE_PrintsWarnings(t *testing.T) {
	s := clitest.NewStubServer()
	s.OnGet("/api/v1/auth/cli-token/validate", clitest.JSONResponse(200, map[string]any{"valid": true, "user_id": "account-A"}))
	defer s.Close()
	s.OnPost(covStepRunPath, clitest.JSONResponse(200, cli.StepRunResult{
		StepID: "reconcile", StepType: "agent_run", Adapter: "claude_code", Model: "m",
		Output: "ok", Valid: true, Simulated: true,
		Warnings: []string{`prompt references {{ steps.parse.output }} but no --outputs fixture was provided for "parse"`},
	}))
	covSetupCli10(t, s.URL())
	defer func() { stepRunInput = ""; stepRunOutputs = ""; stepRunTierOverride = "" }()

	out, err := captureStdoutCovCli10(t, func() error {
		return routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "reconcile"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "⚠") || !strings.Contains(out, "steps.parse.output") {
		t.Errorf("warning not surfaced in human output:\n%s", out)
	}
}

func TestRoutineStepRunRunE_PrintsVerdictAndOutput(t *testing.T) {
	s := clitest.NewStubServer()
	s.OnGet("/api/v1/auth/cli-token/validate", clitest.JSONResponse(200, map[string]any{"valid": true, "user_id": "account-A"}))
	defer s.Close()
	s.OnPost(covStepRunPath, clitest.JSONResponse(200, cli.StepRunResult{
		StepID: "extract", StepType: "agent_run", Adapter: "claude_code", Model: "claude-haiku-4-5",
		Output: `{"total":42}`, Valid: true, CostUSD: usdPtr(0.0021), TokensIn: 120, TokensOut: 40,
		DurationMs: 4210, Simulated: true,
	}))
	covSetupCli10(t, s.URL())
	stepRunInput = `{"name":"sample.pdf"}`
	stepRunTierOverride = "fast"
	defer func() { stepRunInput = ""; stepRunTierOverride = "" }()

	out, err := captureStdoutCovCli10(t, func() error {
		return routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "extract"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "PASS") || !strings.Contains(out, "claude-haiku-4-5") {
		t.Errorf("verdict/model line missing:\n%s", out)
	}
	if !strings.Contains(out, "live execution (no run record)") {
		t.Errorf("simulation marker missing:\n%s", out)
	}
	if !strings.Contains(out, "\"total\": 42") {
		t.Errorf("pretty output missing:\n%s", out)
	}
}

func TestRoutineStepRunRunE_FailVerdictShowsReason(t *testing.T) {
	s := clitest.NewStubServer()
	s.OnGet("/api/v1/auth/cli-token/validate", clitest.JSONResponse(200, map[string]any{"valid": true, "user_id": "account-A"}))
	defer s.Close()
	s.OnPost(covStepRunPath, clitest.JSONResponse(200, cli.StepRunResult{
		StepID: "extract", StepType: "agent_run", Adapter: "claude_code", Model: "m",
		Output: "not json", Valid: false, ValidationReason: "output is not valid JSON", Simulated: true,
	}))
	covSetupCli10(t, s.URL())
	defer func() { stepRunInput = ""; stepRunTierOverride = "" }()

	out, err := captureStdoutCovCli10(t, func() error {
		return routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "extract"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, "FAIL") || !strings.Contains(out, "output is not valid JSON") {
		t.Errorf("fail verdict / reason missing:\n%s", out)
	}
}

func TestRoutineStepRunRunE_FormatJSON(t *testing.T) {
	s := clitest.NewStubServer()
	s.OnGet("/api/v1/auth/cli-token/validate", clitest.JSONResponse(200, map[string]any{"valid": true, "user_id": "account-A"}))
	defer s.Close()
	s.OnPost(covStepRunPath, clitest.JSONResponse(200, cli.StepRunResult{
		StepID: "extract", StepType: "agent_run", Output: "done", Valid: true, Simulated: true,
	}))
	covSetupCli10(t, s.URL())
	defer func() { stepRunInput = ""; stepRunTierOverride = ""; flagFormat = "" }()
	flagFormat = "json"

	out, err := captureStdoutCovCli10(t, func() error {
		return routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "extract"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if !strings.Contains(out, `"output": "done"`) || !strings.Contains(out, `"simulated": true`) || !strings.Contains(out, `"execution_mode": "live"`) {
		t.Errorf("json envelope missing fields:\n%s", out)
	}
}

// TestRoutineStepRunRunE_DeterministicStepOmitsAdapterLine pins #1423 item
// 3's human-view rendering: a transform/http/script step_run response has
// no Adapter/Model/tokens (agent_run-only), so the CLI must not print a
// misleading "[ ]" bracket or "0→0 tok" line for it.
func TestRoutineStepRunRunE_DeterministicStepOmitsAdapterLine(t *testing.T) {
	s := clitest.NewStubServer()
	s.OnGet("/api/v1/auth/cli-token/validate", clitest.JSONResponse(200, map[string]any{"valid": true, "user_id": "account-A"}))
	defer s.Close()
	s.OnPost(covStepRunPath, clitest.JSONResponse(200, cli.StepRunResult{
		StepID: "normalize", StepType: "transform", Output: `{"a":1}`, Valid: true,
		DurationMs: 3, Simulated: true,
	}))
	covSetupCli10(t, s.URL())
	defer func() { stepRunInput = ""; stepRunTierOverride = "" }()

	out, err := captureStdoutCovCli10(t, func() error {
		return routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "normalize"})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if strings.Contains(out, "[ ]") || strings.Contains(out, "0→0 tok") {
		t.Errorf("should not print an empty adapter bracket or token line for a deterministic step:\n%s", out)
	}
	if !strings.Contains(out, "PASS") || !strings.Contains(out, "transform") {
		t.Errorf("verdict/step_type missing:\n%s", out)
	}
	if !strings.Contains(out, "live execution (no run record)") {
		t.Errorf("simulation marker missing:\n%s", out)
	}
}

func TestRoutineStepRunRunE_ServerError(t *testing.T) {
	s := clitest.NewStubServer()
	s.OnGet("/api/v1/auth/cli-token/validate", clitest.JSONResponse(200, map[string]any{"valid": true, "user_id": "account-A"}))
	defer s.Close()
	s.OnPost(covStepRunPath, clitest.ErrorResponse(404, "step not found: ghost"))
	covSetupCli10(t, s.URL())
	defer func() { stepRunInput = ""; stepRunTierOverride = "" }()
	if err := routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "ghost"}); err == nil {
		t.Error("expected error from 404")
	}
}

func TestRoutineStepRunRunE_BadFixture(t *testing.T) {
	covSetupCli10(t, "http://127.0.0.1:0")
	stepRunInput = `{broken`
	defer func() { stepRunInput = "" }()
	if err := routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "extract"}); err == nil {
		t.Error("expected error from malformed --input")
	}
}

func TestRoutineStepRunRunE_NoAuth(t *testing.T) {
	covSetupCli10(t, "http://127.0.0.1:0")
	cliCfg = &cli.CLIConfig{}
	defer func() { stepRunInput = "" }()
	if err := routineStepRunCmd.RunE(routineStepRunCmd, []string{"parse-invoice", "extract"}); err == nil ||
		!strings.Contains(err.Error(), "not logged in") {
		t.Errorf("expected not-logged-in, got %v", err)
	}
}

func TestRoutineStepRunUnknownNeedsConfirmation(t *testing.T) {
	t.Setenv("CREWSHIP_CONFIG", filepath.Join(t.TempDir(), "cli-config.yaml"))
	client := cli.NewClient(attemptTestURL(t), "token", "cabcdefghijklmnopqrs")
	calls := 0
	attempt := func(confirm string) error {
		_, err := runLiveStep(client, "routine", "publish", confirm, func() (*cli.StepRunResult, error) {
			calls++
			if calls <= 2 {
				return nil, &cli.APIError{Status: 502, Detail: "secret"}
			}
			return &cli.StepRunResult{StepID: "publish", StepType: "http"}, nil
		})
		return err
	}
	code := func(err error) string {
		t.Helper()
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected safe uncertainty warning, got %v", err)
		}
		_, id, ok := strings.Cut(err.Error(), "--confirm-repeat ")
		if !ok || len(id) != 32 {
			t.Fatal(err)
		}
		return id
	}
	first := code(attempt(""))
	if code(attempt("")) != first || code(attempt("wrong")) != first || calls != 1 {
		t.Fatal("unconfirmed repeat")
	}
	second := code(attempt(first))
	if first == second || code(attempt(first)) != second || calls != 2 {
		t.Fatal("stale confirmation reused")
	}
	if err := attempt(second); err != nil || calls != 3 {
		t.Fatal(err, calls)
	}
	if err := attempt(second); err == nil || calls != 3 {
		t.Fatal("confirmation reused after success")
	}
}

func attemptTestURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(attemptTestIdentity))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestRoutineStepRunSeparateCredentials(t *testing.T) {
	t.Setenv("CREWSHIP_CONFIG", filepath.Join(t.TempDir(), "cli-config.yaml"))
	a := cli.NewClient(attemptTestURL(t), "token-A", "cabcdefghijklmnopqrs")
	b := cli.NewClient(a.BaseURL, "token-B", a.WorkspaceID)
	calls := 0
	run := func(c *cli.Client, confirm string) error {
		_, err := runLiveStep(c, "routine", "publish", confirm, func() (*cli.StepRunResult, error) {
			calls++
			if c == a {
				return nil, &cli.APIError{Status: 502}
			}
			return &cli.StepRunResult{StepID: "publish", StepType: "http"}, nil
		})
		return err
	}
	err := run(a, "")
	if err == nil {
		t.Fatal("missing A marker")
	}
	_, id, ok := strings.Cut(err.Error(), "--confirm-repeat ")
	if !ok || id == "" {
		t.Fatal(err)
	}
	if err := run(b, id); err == nil || strings.Contains(err.Error(), id) || calls != 1 {
		t.Fatal("B could use A confirmation")
	}
	if err := run(b, ""); err != nil || calls != 2 {
		t.Fatal("B was not isolated", err)
	}
	a2 := cli.NewClient(a.BaseURL, "token-A2", a.WorkspaceID)
	if err := run(a2, ""); err == nil || !strings.Contains(err.Error(), id) || calls != 2 {
		t.Fatal("A marker lost")
	}
	unverified := cli.NewClient(a.BaseURL, "unverified", a.WorkspaceID)
	if err := run(unverified, ""); err == nil || !strings.Contains(err.Error(), "--confirm-repeat") || strings.Contains(err.Error(), id) || calls != 2 {
		t.Fatal("unverified account ran or received another account's confirmation", err)
	}
	if err := run(a2, id); err != nil || calls != 3 {
		t.Fatal("confirmation did not survive login", err)
	}

}

func TestRoutineStepRunHostMismatchBeforePost(t *testing.T) {
	t.Setenv("CREWSHIP_CONFIG", filepath.Join(t.TempDir(), "cli-config.yaml"))
	c := cli.NewClient(attemptTestURL(t), "token", "cabcdefghijklmnopqrs")
	c.TokenHost = "wrong.test"
	_, err := runLiveStep(c, "routine", "publish", "", func() (*cli.StepRunResult, error) {
		return c.WithSinglePost().StepRunRoutine(t.Context(), "routine", "publish", nil, nil, "")
	})
	if err == nil || strings.Contains(err.Error(), "unknown") {
		t.Fatal("local refusal treated as live", err)
	}
	c.TokenHost = ""
	_, err = runLiveStep(c, "routine", "publish", "", func() (*cli.StepRunResult, error) {
		return &cli.StepRunResult{StepID: "publish", StepType: "http"}, nil
	})
	if err != nil {
		t.Fatal("false warning left behind", err)
	}
}
