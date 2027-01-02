package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestPublicAccountSignupNeutral(t *testing.T) {
	guardCLIState(t)
	var first string
	for _, scenario := range []string{"new", "existing"} {
		t.Run(scenario, func(t *testing.T) {
			stub := covSetupCli5(t)
			flagFormat = "json"
			covSetFlagCli5(t, authSignupCmd, "full-name", " Zoë Smith ")
			stub.OnPost("/api/v1/auth/signup", clitest.JSONResponse(202, map[string]any{
				"ok": true, "message": scenario, "user_id": "private-user", "cli_token": "private-token",
			}))
			out, err := runPublicCommand(t, authSignupCmd, " private-password \r\n", "person@example.test")
			if err != nil {
				t.Fatal(err)
			}
			var receipt map[string]any
			if json.Unmarshal([]byte(out), &receipt) != nil || receipt["ok"] != true || receipt["status"] != float64(202) || strings.Contains(out, "private") {
				t.Fatal("expected a safe signup acknowledgement")
			}
			if first != "" && first != out {
				t.Fatal("registration disclosed account existence")
			}
			first = out
			call := checkAnonymousCall(t, stub)
			var body map[string]string
			clitest.MustDecodeJSONBody(call.Body, &body)
			if len(body) != 3 || body["email"] != "person@example.test" || body["full_name"] != "Zoë Smith" || body["password"] != " private-password " {
				t.Fatal("incorrect signup payload")
			}
		})
	}
}

func TestPublicAccountSignupDisabled(t *testing.T) {
	stub := covSetupCli5(t)
	covSetFlagCli5(t, authSignupCmd, "full-name", "Test User")
	stub.OnPost("/api/v1/auth/signup", clitest.JSONResponse(403, map[string]string{"error": "private"}))
	out, err := runPublicCommand(t, authSignupCmd, "private-password", "person@example.test")
	if err == nil || !strings.Contains(err.Error(), "registration is unavailable") || strings.Contains(err.Error(), "private") || out != "" {
		t.Fatal("expected a safe refusal without a confirmation")
	}
	checkAnonymousCall(t, stub)
}
