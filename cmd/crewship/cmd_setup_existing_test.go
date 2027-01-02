package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func existingSetup(t *testing.T) *clitest.StubServer {
	t.Helper()
	stub := covSetupCli5(t)
	saveSetupFlagsCov(t)
	setupCrewFlag, setupAdapterFlag, setupYesFlag = "software-development", "CLAUDE_CODE", true
	flagFormat = "json"
	t.Setenv("ANTHROPIC_API_KEY", "private-unused")
	covSetFlagCli5(t, setupCmd, "existing-access", "true")
	return stub
}

func TestRunSetupExistingAccess(t *testing.T) {
	guardCLIState(t)
	for _, paired := range []string{"true", "false"} {
		t.Run(paired, func(t *testing.T) {
			stub := existingSetup(t)
			covSetFlagCli5(t, setupCmd, "pairing-mode", paired)
			covSetFlagCli5(t, setupCmd, "crew-name", "Platform")
			stub.OnPost("/api/v1/onboarding/setup", clitest.JSONResponse(201, map[string]any{
				"workspace_id": "w", "crew_id": "c", "agent_id": "a", "agent_ids": []string{"a", "b"}, "agent_count": 2, "token": "private",
			}))
			var err error
			out := covCaptureAll(t, func() { err = runSetup(setupCmd, nil) })
			var got map[string]any
			if err != nil || json.Unmarshal([]byte(out), &got) != nil || got["agent_count"] != float64(2) || got["crew_id"] != "c" || strings.Contains(out, "private") {
				t.Fatalf("invalid receipt: %v", err)
			}
			calls := stub.CallsFor("POST", "/api/v1/onboarding/setup")
			if len(calls) != 1 {
				t.Fatal("expected one deployment")
			}
			var body map[string]any
			clitest.MustDecodeJSONBody(calls[0].Body, &body)
			if body["crew_template_slug"] != setupCrewFlag || body["crew_name"] != "Platform" || body["pairing_mode"] != (paired == "true") || strings.Contains(string(calls[0].Body), "credential_") {
				t.Fatal("wrong template, pairing or credential fields")
			}
		})
	}
}

func TestRunSetupExistingAccessConflict(t *testing.T) {
	stub := existingSetup(t)
	stub.OnPost("/api/v1/onboarding/setup", clitest.ErrorResponse(409, "Crew slug already exists"))
	var err error
	out := covCaptureAll(t, func() { err = runSetup(setupCmd, nil) })
	if out != "" || cli.ExitCodeFor(err) != cli.ExitConflict || !strings.Contains(err.Error(), "--crew-name") || len(stub.Calls()) != 1 {
		t.Fatalf("expected a recoverable conflict without replay, got exit %d and %d requests: %v", cli.ExitCodeFor(err), len(stub.Calls()), err)
	}
}

func TestRunSetupExistingAccessRejectsToken(t *testing.T) {
	stub := existingSetup(t)
	setupAPIKeyFlag = "private-token"
	if err := runSetup(setupCmd, nil); err == nil || len(stub.Calls()) != 0 {
		t.Fatal("contradictory access flags reached server")
	}
}

func TestRunSetupExistingAccessIncomplete(t *testing.T) {
	stub := existingSetup(t)
	stub.OnPost("/api/v1/onboarding/setup", clitest.JSONResponse(200, map[string]bool{"ok": true}))
	var err error
	out := covCaptureAll(t, func() { err = runSetup(setupCmd, nil) })
	if err == nil || out != "" || len(stub.Calls()) != 1 {
		t.Fatal("incomplete confirmation must not report success or retry")
	}
}

func TestRunSetupCodedConflict(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct {
		code  string
		hints []string
	}{
		{"crew_slug_conflict", []string{"--crew-name", "--existing-access", "omitting --token and --api-key"}},
		{"onboarding_completed", []string{"open Chat", "choose an agent"}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			stub := existingSetup(t)
			covSetFlagCli5(t, setupCmd, "existing-access", "false")
			setupAPIKeyFlag = "private-token"
			stub.OnPost("/api/v1/onboarding/setup", clitest.JSONResponse(409, map[string]string{"code": tc.code, "error": "different server wording"}))
			var err error
			out := covCaptureAll(t, func() { err = runSetup(setupCmd, nil) })
			envelope := cli.NewErrorEnvelope(err)
			if out != "" || cli.ExitCodeFor(err) != cli.ExitConflict || envelope.Error.Extensions["code"] != tc.code || len(stub.Calls()) != 1 {
				t.Fatal("lost conflict details or replayed setup")
			}
			for _, hint := range tc.hints {
				if !strings.Contains(err.Error(), hint) {
					t.Errorf("missing %s", hint)
				}
			}
			if strings.Contains(err.Error(), "private-token") {
				t.Fatal("printed provider token")
			}
		})
	}
}
