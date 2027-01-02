package main

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

const covCredIDCli3 = "ccred00000000000000000aa"

// ─── resolveCredentialID ────────────────────────────────────────────────

func TestResolveCredentialID(t *testing.T) {
	t.Run("CUID passthrough", func(t *testing.T) {
		covStub(t) // ensures no accidental network use
		got, err := resolveCredentialID(newAPIClient(), covCredIDCli3)
		if err != nil {
			t.Fatalf("resolveCredentialID: %v", err)
		}
		if got != covCredIDCli3 {
			t.Errorf("got %q want %q", got, covCredIDCli3)
		}
	})

	t.Run("name lookup", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet("/api/v1/credentials", clitest.JSONResponse(200, []map[string]any{
			{"id": "cid1", "name": "other"},
			{"id": covCredIDCli3, "name": "gh-token"},
		}))
		got, err := resolveCredentialID(newAPIClient(), "gh-token")
		if err != nil {
			t.Fatalf("resolveCredentialID: %v", err)
		}
		if got != covCredIDCli3 {
			t.Errorf("got %q want %q", got, covCredIDCli3)
		}
	})

	t.Run("not found", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet("/api/v1/credentials", clitest.JSONResponse(200, []map[string]any{}))
		_, err := resolveCredentialID(newAPIClient(), "ghost")
		if err == nil || !strings.Contains(err.Error(), `credential "ghost" not found`) {
			t.Fatalf("expected not-found error, got %v", err)
		}
	})

	t.Run("list error", func(t *testing.T) {
		stub := covStub(t)
		stub.OnGet("/api/v1/credentials", clitest.ErrorResponse(500, "list broke"))
		_, err := resolveCredentialID(newAPIClient(), "ghost")
		if err == nil || !strings.Contains(err.Error(), "list broke") {
			t.Fatalf("expected list error, got %v", err)
		}
	})
}

// ─── testCredentialValue ────────────────────────────────────────────────

func TestTestCredentialValue(t *testing.T) {
	t.Run("skips SECRET type", func(t *testing.T) {
		covStub(t)
		valid, _, msg := testCredentialValue(newAPIClient(), "GITHUB", "SECRET", "v")
		if !valid || msg != "" {
			t.Errorf("SECRET should skip validation: valid=%v msg=%q", valid, msg)
		}
	})
	t.Run("skips NONE / empty provider", func(t *testing.T) {
		covStub(t)
		for _, p := range []string{"", "NONE"} {
			if valid, _, _ := testCredentialValue(newAPIClient(), p, "API_KEY", "v"); !valid {
				t.Errorf("provider %q should skip validation", p)
			}
		}
	})
	t.Run("OAuth tokens are probed, not skipped", func(t *testing.T) {
		// testCredentialValue used to short-circuit any sk-ant-oat value to
		// (true, "") without contacting the server, on the false claim that
		// OAuth tokens cannot be validated. probeAnthropicCredential
		// authenticates exactly this token shape against /v1/messages, so
		// that short-circuit hid a real check from the CLI operator. This
		// pins the opposite property, against a stub so no unit test reaches
		// the real api.anthropic.com — see
		// internal/api/credentials_test_endpoint_cov_test.go's
		// TestProbeProvider_AnthropicOAuthAndDefault for the same pattern on
		// the server side.
		stub := covStub(t)
		stub.OnPost("/api/v1/credentials/test",
			clitest.JSONResponse(200, map[string]any{"valid": false, "error": "401 from provider"}))
		valid, _, msg := testCredentialValue(newAPIClient(), "ANTHROPIC", "API_KEY", "sk-ant-oat-xyz")
		if valid || msg != "401 from provider" {
			t.Errorf("got valid=%v msg=%q, want the stubbed server response to be honored", valid, msg)
		}
		calls := stub.CallsFor("POST", "/api/v1/credentials/test")
		if len(calls) != 1 {
			t.Fatalf("expected sk-ant-oat* to be posted to the test endpoint, got %d calls", len(calls))
		}
		var body map[string]any
		clitest.MustDecodeJSONBody(calls[0].Body, &body)
		if body["provider"] != "ANTHROPIC" || body["type"] != "API_KEY" || body["value"] != "sk-ant-oat-xyz" {
			t.Errorf("test body wrong: %v", body)
		}
	})
	t.Run("posts to test endpoint and decodes", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost("/api/v1/credentials/test",
			clitest.JSONResponse(200, map[string]any{"valid": false, "error": "401 from provider"}))
		valid, _, msg := testCredentialValue(newAPIClient(), "GITHUB", "API_KEY", "ghp_x")
		if valid || msg != "401 from provider" {
			t.Errorf("got valid=%v msg=%q", valid, msg)
		}
		calls := stub.CallsFor("POST", "/api/v1/credentials/test")
		if len(calls) != 1 {
			t.Fatalf("expected 1 test POST, got %d", len(calls))
		}
		var body map[string]any
		clitest.MustDecodeJSONBody(calls[0].Body, &body)
		if body["provider"] != "GITHUB" || body["type"] != "API_KEY" || body["value"] != "ghp_x" {
			t.Errorf("test body wrong: %v", body)
		}
	})
	t.Run("server error", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost("/api/v1/credentials/test", clitest.ErrorResponse(500, "validator down"))
		valid, _, msg := testCredentialValue(newAPIClient(), "GITHUB", "API_KEY", "v")
		if valid || !strings.Contains(msg, "test request failed") {
			t.Errorf("got valid=%v msg=%q", valid, msg)
		}
	})
	t.Run("malformed response body", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost("/api/v1/credentials/test", clitest.TextResponse(200, "not json"))
		valid, _, msg := testCredentialValue(newAPIClient(), "GITHUB", "API_KEY", "v")
		if valid || msg != "failed to read test result" {
			t.Errorf("got valid=%v msg=%q", valid, msg)
		}
	})
	t.Run("transport error", func(t *testing.T) {
		covStub(t)
		cliCfg.Server = "http://127.0.0.1:1"
		valid, _, msg := testCredentialValue(newAPIClient(), "GITHUB", "API_KEY", "v")
		if valid || !strings.Contains(msg, "test request failed") {
			t.Errorf("got valid=%v msg=%q", valid, msg)
		}
	})
}

// ─── confirmInvalidKey (non-TTY paths) ──────────────────────────────────

func TestConfirmInvalidKey_NonTTY(t *testing.T) {
	// Test stdin is a pipe, never a TTY, so the plain-stdin fallback runs.
	cases := []struct {
		input string
		want  bool
	}{
		{"y\n", true},
		{"YES\n", true},
		{"n\n", false},
		{"", false}, // EOF without input
	}
	for _, tc := range cases {
		t.Run("input "+strings.TrimSpace(tc.input), func(t *testing.T) {
			covWithStdin(t, tc.input)
			if got := confirmInvalidKey("provider said no"); got != tc.want {
				t.Errorf("confirmInvalidKey(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

// ─── credential list / get ──────────────────────────────────────────────

func TestCredListCmd(t *testing.T) {
	stub := covStub(t)
	system := "system"
	svc := "grafana"
	stub.OnGet("/api/v1/credentials", clitest.JSONResponse(200, []map[string]any{
		{"id": "c1", "name": "user-key", "type": "API_KEY", "provider": "GITHUB", "status": "ACTIVE",
			"_count_agent_credentials": 2},
		{"id": "c2", "name": "auto-key", "type": "SECRET", "provider": "NONE", "status": "ACTIVE",
			"created_by_actor_type": system, "provisioned_for_service": svc},
	}))

	out := covCaptureStdoutCli3(t, func() {
		if err := credListCmd.RunE(credListCmd, nil); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	if !strings.Contains(out, "user-key") || !strings.Contains(out, "auto-key") {
		t.Errorf("rows missing: %q", out)
	}
	if !strings.Contains(out, "user") {
		t.Errorf("default 'user' source missing: %q", out)
	}
	if !strings.Contains(out, "system (grafana)") {
		t.Errorf("system+service source missing: %q", out)
	}
}

func TestCredListCmd_APIError(t *testing.T) {
	stub := covStub(t)
	stub.OnGet("/api/v1/credentials", clitest.ErrorResponse(500, "nope"))
	if err := credListCmd.RunE(credListCmd, nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestCredGetCmd(t *testing.T) {
	stub := covStub(t)
	stub.OnGet("/api/v1/credentials/"+covCredIDCli3, clitest.JSONResponse(200, map[string]any{
		"id": covCredIDCli3, "name": "gh-token", "type": "API_KEY", "provider": "GITHUB",
		"status": "ACTIVE", "scope": "WORKSPACE", "created_at": "2026-06-01T00:00:00Z",
	}))

	out := covCaptureStdoutCli3(t, func() {
		if err := credGetCmd.RunE(credGetCmd, []string{covCredIDCli3}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	for _, want := range []string{"gh-token", "API_KEY", "GITHUB", "WORKSPACE"} {
		if !strings.Contains(out, want) {
			t.Errorf("detail output missing %q: %q", want, out)
		}
	}
}

func TestCredGetCmd_NotFound(t *testing.T) {
	stub := covStub(t)
	// #1075: resolveCredentialID now verifies the CUID-shaped arg against its
	// single-resource endpoint first. A real-but-missing id 404s there, so
	// resolution falls back to the name scan (the list), which also finds
	// nothing — yielding a client-side NotFound (ExitNotFound) instead of a
	// doomed detail GET. Both the verify GET and the list scan must be stubbed.
	stub.OnGet("/api/v1/credentials/"+covCredIDCli3, clitest.ErrorResponse(404, "credential not found"))
	stub.OnGet("/api/v1/credentials", clitest.JSONResponse(200, []map[string]any{}))
	err := credGetCmd.RunE(credGetCmd, []string{covCredIDCli3})
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not-found, got %v", err)
	}
	if code := cli.ExitCodeFor(err); code != cli.ExitNotFound {
		t.Fatalf("expected ExitNotFound(%d), got %d (%v)", cli.ExitNotFound, code, err)
	}
}

// ─── rotations ──────────────────────────────────────────────────────────

func TestCredRotationsCmd(t *testing.T) {
	stub := covStub(t)
	stub.OnGet("/api/v1/credentials/"+covCredIDCli3+"/rotations",
		clitest.JSONResponse(200, []map[string]any{
			{"id": "rot1", "credential_id": covCredIDCli3, "grace_seconds": 3600,
				"rotated_at": "2026-06-01T10:00:00Z", "expires_at": "2026-06-01T11:00:00Z",
				"rotated_by": "user1", "status": "ACTIVE", "old_value_gone": false},
		}))

	out := covCaptureStdoutCli3(t, func() {
		if err := credRotationsCmd.RunE(credRotationsCmd, []string{covCredIDCli3}); err != nil {
			t.Errorf("RunE: %v", err)
		}
	})
	if !strings.Contains(out, "rot1") || !strings.Contains(out, "3600") {
		t.Errorf("rotation row missing: %q", out)
	}
	if !strings.Contains(out, "2026-06-01 10:00:00") {
		t.Errorf("rotated_at not reformatted: %q", out)
	}
}

// ─── audit ──────────────────────────────────────────────────────────────

func TestCredAuditCmd(t *testing.T) {
	t.Run("limit validation", func(t *testing.T) {
		covStub(t)
		covResetFlags(t, credAuditCmd)
		if err := credAuditCmd.Flags().Set("limit", "0"); err != nil {
			t.Fatal(err)
		}
		err := credAuditCmd.RunE(credAuditCmd, []string{covCredIDCli3})
		if err == nil || !strings.Contains(err.Error(), "--limit must be between 1 and 500") {
			t.Fatalf("expected limit error, got %v", err)
		}
	})

	t.Run("happy path with field fallbacks", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, credAuditCmd)
		agent := "agent-1"
		ip := "10.0.0.1"
		stub.OnGet("/api/v1/credentials/"+covCredIDCli3+"/audit",
			clitest.JSONResponse(200, []map[string]any{
				{"id": "e1", "event_type": "USE", "agent_id": agent, "ip_address": ip,
					"occurred_at": "2026-06-01T10:00:00.123456Z"},
				{"id": "e2", "event_type": "ROTATE", "occurred_at": "2026-06-01T11:00:00Z"},
			}))

		out := covCaptureStdoutCli3(t, func() {
			if err := credAuditCmd.RunE(credAuditCmd, []string{covCredIDCli3}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if !strings.Contains(out, "USE") || !strings.Contains(out, "ROTATE") {
			t.Errorf("event rows missing: %q", out)
		}
		if !strings.Contains(out, "agent-1") || !strings.Contains(out, "10.0.0.1") {
			t.Errorf("agent/ip columns missing: %q", out)
		}
		calls := stub.CallsFor("GET", "/api/v1/credentials/"+covCredIDCli3+"/audit")
		if len(calls) != 1 || !strings.Contains(calls[0].Query, "limit=50") {
			t.Errorf("expected limit=50 default, got %+v", calls)
		}
	})
}

// ─── test-stored ────────────────────────────────────────────────────────

func TestCredTestStoredCmd(t *testing.T) {
	path := "/api/v1/credentials/" + covCredIDCli3 + "/test"

	t.Run("valid", func(t *testing.T) {
		stub := covStub(t)
		// supported:true — this subtest is about a probe that ran and passed.
		// Without it the command takes the "not checked" branch instead, which
		// also returns nil and would leave this case silently unexercised.
		stub.OnPost(path, clitest.JSONResponse(200, map[string]any{"valid": true, "supported": true}))
		if err := credTestStoredCmd.RunE(credTestStoredCmd, []string{covCredIDCli3}); err != nil {
			t.Fatalf("RunE: %v", err)
		}
	})

	t.Run("invalid with message", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(path, clitest.JSONResponse(200, map[string]any{"valid": false, "error": "expired key"}))
		err := credTestStoredCmd.RunE(credTestStoredCmd, []string{covCredIDCli3})
		if err == nil || !strings.Contains(err.Error(), "expired key") {
			t.Fatalf("expected invalid error, got %v", err)
		}
	})

	t.Run("invalid without message", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(path, clitest.JSONResponse(200, map[string]any{"valid": false}))
		err := credTestStoredCmd.RunE(credTestStoredCmd, []string{covCredIDCli3})
		if err == nil || !strings.Contains(err.Error(), "validation failed") {
			t.Fatalf("expected generic validation error, got %v", err)
		}
	})

	t.Run("server error", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(path, clitest.ErrorResponse(500, "tester broke"))
		if err := credTestStoredCmd.RunE(credTestStoredCmd, []string{covCredIDCli3}); err == nil {
			t.Fatal("expected error")
		}
	})
}

// ─── default-env-var ────────────────────────────────────────────────────

func TestCredDefaultEnvVarCmd(t *testing.T) {
	t.Run("requires provider", func(t *testing.T) {
		covStub(t)
		covResetFlags(t, credDefaultEnvVarCmd)
		err := credDefaultEnvVarCmd.RunE(credDefaultEnvVarCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "name a provider") {
			t.Fatalf("expected provider-required error, got %v", err)
		}
	})

	t.Run("takes the provider as an argument", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, credDefaultEnvVarCmd)
		stub.OnGet("/api/v1/credentials/default-env-var",
			clitest.JSONResponse(200, map[string]string{"env_var": "OPENAI_API_KEY"}))
		out := covCaptureStdoutCli3(t, func() {
			if err := credDefaultEnvVarCmd.RunE(credDefaultEnvVarCmd, []string{"OPENAI"}); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if strings.TrimSpace(out) != "OPENAI_API_KEY" {
			t.Errorf("output: got %q", out)
		}
		calls := stub.CallsFor("GET", "/api/v1/credentials/default-env-var")
		if len(calls) != 1 || !strings.Contains(calls[0].Query, "provider=OPENAI") {
			t.Errorf("provider query missing: %+v", calls)
		}
	})

	t.Run("refuses two different providers", func(t *testing.T) {
		covStub(t)
		covResetFlags(t, credDefaultEnvVarCmd)
		if err := credDefaultEnvVarCmd.Flags().Set("provider", "GITHUB"); err != nil {
			t.Fatal(err)
		}
		err := credDefaultEnvVarCmd.RunE(credDefaultEnvVarCmd, []string{"OPENAI"})
		if err == nil || !strings.Contains(err.Error(), "provider given twice") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("prints env var", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, credDefaultEnvVarCmd)
		stub.OnGet("/api/v1/credentials/default-env-var",
			clitest.JSONResponse(200, map[string]string{"env_var": "GH_TOKEN"}))
		if err := credDefaultEnvVarCmd.Flags().Set("provider", "GITHUB"); err != nil {
			t.Fatal(err)
		}
		out := covCaptureStdoutCli3(t, func() {
			if err := credDefaultEnvVarCmd.RunE(credDefaultEnvVarCmd, nil); err != nil {
				t.Errorf("RunE: %v", err)
			}
		})
		if strings.TrimSpace(out) != "GH_TOKEN" {
			t.Errorf("output: got %q want GH_TOKEN", out)
		}
		calls := stub.CallsFor("GET", "/api/v1/credentials/default-env-var")
		if len(calls) != 1 || !strings.Contains(calls[0].Query, "provider=GITHUB") {
			t.Errorf("provider query missing: %+v", calls)
		}
		// #1083: the route is now workspace-scoped (wsCtx), so the CLI must
		// send workspace_id like every other credentials command.
		if !strings.Contains(calls[0].Query, "workspace_id") {
			t.Errorf("workspace_id should be sent: %q", calls[0].Query)
		}
	})

	t.Run("no default for provider", func(t *testing.T) {
		stub := covStub(t)
		covResetFlags(t, credDefaultEnvVarCmd)
		stub.OnGet("/api/v1/credentials/default-env-var",
			clitest.JSONResponse(200, map[string]string{"env_var": ""}))
		if err := credDefaultEnvVarCmd.Flags().Set("provider", "WEIRD"); err != nil {
			t.Fatal(err)
		}
		err := credDefaultEnvVarCmd.RunE(credDefaultEnvVarCmd, nil)
		if err == nil || !strings.Contains(err.Error(), "no default env var") {
			t.Fatalf("expected no-default error, got %v", err)
		}
	})
}

// TestCredTestStoredCmd_UnsupportedProviderIsNotReportedValid pins the CLI half
// of the probe-support fix.
//
// probeProvider's default branch answers an unprobeable provider with
// {valid:true, error:"No validation available for this provider"} — literally
// true (nothing failed) and, printed through PrintSuccess, indistinguishable
// from a credential that was checked and passed. `crewship credential
// test-stored notion-key` claimed "is valid" for a key nobody had contacted
// Notion about.
//
// The server now sends `supported`, and the CLI must say which of the two
// happened. The distinction matters most in exactly the situation the command
// exists for: an operator checking whether a credential still works before
// relying on it.
func TestCredTestStoredCmd_UnsupportedProviderIsNotReportedValid(t *testing.T) {
	path := "/api/v1/credentials/" + covCredIDCli3 + "/test"

	t.Run("provider login explains why it was not checked", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(path, clitest.JSONResponse(200, map[string]any{
			"valid": true, "supported": false,
			"error": "CLI login is delivered to the agent; an API-key probe cannot validate it",
		}))
		out, err := captureStderrCov(t, func() error {
			return credTestStoredCmd.RunE(credTestStoredCmd, []string{covCredIDCli3})
		})
		if err != nil || !strings.Contains(out, "not checked") || !strings.Contains(out, "API-key probe") || strings.Contains(out, "is valid") {
			t.Fatalf("CLI gave a false login verdict: output=%q err=%v", out, err)
		}
	})

	t.Run("unsupported provider reports not checked", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(path, clitest.JSONResponse(200, map[string]any{
			"valid":     true,
			"supported": false,
			"error":     "No validation available for this provider",
		}))
		out, err := captureStderrCov(t, func() error {
			return credTestStoredCmd.RunE(credTestStoredCmd, []string{covCredIDCli3})
		})
		if err != nil {
			t.Fatalf("an unprobeable credential is not an error, just unverified: %v", err)
		}
		if strings.Contains(out, "is valid") {
			t.Errorf("CLI claimed validity for a provider it never contacted; output:\n%s", out)
		}
		if !strings.Contains(strings.ToLower(out), "not checked") {
			t.Errorf("CLI must say the credential was not checked; output:\n%s", out)
		}
	})

	t.Run("supported provider still reports valid", func(t *testing.T) {
		stub := covStub(t)
		stub.OnPost(path, clitest.JSONResponse(200, map[string]any{
			"valid": true, "supported": true,
		}))
		out, err := captureStderrCov(t, func() error {
			return credTestStoredCmd.RunE(credTestStoredCmd, []string{covCredIDCli3})
		})
		if err != nil {
			t.Fatalf("RunE: %v", err)
		}
		if !strings.Contains(out, "is valid") {
			t.Errorf("a real probe that passed must still read as valid; output:\n%s", out)
		}
	})
}
