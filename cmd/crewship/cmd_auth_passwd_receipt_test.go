package main

import (
	"encoding/json"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestAuthPasswdMachineReceipt(t *testing.T) {
	for _, format := range []string{"json", "yaml", "ndjson"} {
		t.Run(format, func(t *testing.T) {
			stub := covSetupCli5(t)
			flagFormat = format
			covSetFlagCli5(t, authPasswdCmd, "revoke-cli-tokens", "true")
			stub.OnPost("/api/v1/users/me/password", clitest.JSONResponse(200, map[string]any{
				"success": true, "sessions_revoked": 0, "cli_tokens_revoked": 3, "unexpected": "private",
			}))
			var err error
			out := covCaptureAll(t, func() {
				withStdin(t, "oldpassword1\nbrandnew123\n", func() {
					err = authPasswdCmd.RunE(authPasswdCmd, nil)
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if format == "yaml" {
				err = yaml.Unmarshal([]byte(out), &got)
			} else {
				err = json.Unmarshal([]byte(out), &got)
			}
			if err != nil || len(got) != 3 || got["success"] != true {
				t.Fatal("expected only the password change confirmation")
			}
			if format == "yaml" {
				if got["sessions_revoked"] != 0 || got["cli_tokens_revoked"] != 3 {
					t.Fatal("wrong YAML revocation counts")
				}
			} else if got["sessions_revoked"] != float64(0) || got["cli_tokens_revoked"] != float64(3) {
				t.Fatal("wrong JSON revocation counts")
			}
		})
	}
}

func TestAuthPasswdUnconfirmedResponse(t *testing.T) {
	stub := covSetupCli5(t)
	flagFormat = "json"
	stub.OnPost("/api/v1/users/me/password", clitest.JSONResponse(200, map[string]any{"success": false}))
	var err error
	out := covCaptureAll(t, func() {
		withStdin(t, "oldpassword1\nbrandnew123\n", func() {
			err = authPasswdCmd.RunE(authPasswdCmd, nil)
		})
	})
	if err == nil || out != "" {
		t.Fatal("an unconfirmed response must not print success")
	}
}
