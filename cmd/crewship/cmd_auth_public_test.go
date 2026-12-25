package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func runPublicCommand(t *testing.T, cmd *cobra.Command, input string, args ...string) (string, error) {
	t.Helper()
	cmd.SetIn(strings.NewReader(input))
	t.Cleanup(func() { cmd.SetIn(nil) })
	var err error
	out := covCaptureAll(t, func() { err = cmd.RunE(cmd, args) })
	return out, err
}

func TestPublicAccountForgotNeutral(t *testing.T) {
	stub := covSetupCli5(t)
	flagFormat = "json"
	stub.OnPost("/api/v1/auth/forgot", clitest.JSONResponse(200, map[string]any{"ok": true, "message": "private", "exists": true}))
	out, err := runPublicCommand(t, authForgotCmd, "", "person@example.test")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, "If the account") || strings.Contains(out, "private") || strings.Contains(out, "person@") {
		t.Fatal("expected a neutral confirmation")
	}
	call := checkAnonymousCall(t, stub)
	var body map[string]string
	clitest.MustDecodeJSONBody(call.Body, &body)
	if len(body) != 1 || body["email"] != "person@example.test" {
		t.Fatal("expected only the email")
	}
}

func TestPublicAccountResetFromStdin(t *testing.T) {
	stub := covSetupCli5(t)
	flagFormat = "json"
	stub.OnPost("/api/v1/auth/reset", clitest.JSONResponse(200, map[string]any{"ok": true, "token": "private-token"}))
	out, err := runPublicCommand(t, authResetCmd, "private-token\r\n private-password ")
	if err != nil || !json.Valid([]byte(out)) || strings.Contains(out, "private") {
		t.Fatal("expected a confirmation without credentials")
	}
	call := checkAnonymousCall(t, stub)
	var body map[string]string
	clitest.MustDecodeJSONBody(call.Body, &body)
	if len(body) != 2 || body["token"] != "private-token" || body["new_password"] != " private-password " {
		t.Fatal("incorrect reset payload")
	}
}

func TestPublicAccountResetRequiresBothLines(t *testing.T) {
	stub := covSetupCli5(t)
	for _, input := range []string{"", "\nprivate-password", "private-token\n", "private-token\nshort"} {
		out, err := runPublicCommand(t, authResetCmd, input)
		if err == nil || out != "" || strings.Contains(err.Error(), "private") {
			t.Fatal("expected a local input error")
		}
	}
	if len(stub.Calls()) != 0 {
		t.Fatal("incomplete credentials reached the server")
	}
}

func TestPublicAccountResetRedactsErrors(t *testing.T) {
	for _, status := range []int{400, 500} {
		stub := covSetupCli5(t)
		stub.OnPost("/api/v1/auth/reset", clitest.JSONResponse(status, map[string]string{"error": "private-token"}))
		out, err := runPublicCommand(t, authResetCmd, "private-token\nprivate-password\n")
		if err == nil || out != "" || strings.Contains(err.Error(), "private") {
			t.Fatal("expected a safe error")
		}
		checkAnonymousCall(t, stub)
	}
}

func TestPublicAccountResetRefusesRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/reset" {
			t.Error("followed a redirect with reset credentials")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	covSetupCli10(t, server.URL)
	flagServer = server.URL
	out, err := runPublicCommand(t, authResetCmd, "private-token\nprivate-password\n")
	if err == nil || !strings.Contains(err.Error(), "direct server URL") || out != "" {
		t.Fatal("expected a direct URL requirement")
	}
}

func TestPublicAccountStreams(t *testing.T) {
	guardCLIState(t)
	receipts := map[string]string{}
	for _, tc := range []struct {
		cmd          *cobra.Command
		path         string
		status, exit int
	}{
		{authSignupCmd, "auth/signup", 202, 0}, {authSignupCmd, "auth/signup", 409, 0},
		{authForgotCmd, "auth/forgot", 200, 0}, {authForgotCmd, "auth/forgot", 404, 0},
		{authSignupCmd, "auth/signup", 403, cli.ExitAuth}, {authSignupCmd, "auth/signup", 400, cli.ExitValidation},
		{authForgotCmd, "auth/forgot", 503, cli.ExitServer}, {initCmd, "bootstrap", 500, cli.ExitServer},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.path, tc.status), func(t *testing.T) {
			stub := covSetupCli5(t)
			flagFormat = "json"
			stub.OnPost("/api/v1/"+tc.path, clitest.JSONResponse(tc.status, map[string]any{"ok": tc.status < 300, "error": "private-password"}))
			covSetFlagCli5(t, authSignupCmd, "full-name", "Test User")
			covSetFlagCli5(t, initCmd, "email", "test@example.test")
			covSetFlagCli5(t, initCmd, "name", "Test User")
			covSetFlagCli5(t, initCmd, "password-stdin", "true")
			tc.cmd.SetIn(strings.NewReader("private-password\n"))
			t.Cleanup(func() { tc.cmd.SetIn(nil) })
			var stderr string
			stdout, err := captureStdoutCovCli10(t, func() error {
				var e error
				stderr, e = captureStderrCov(t, func() error { return tc.cmd.RunE(tc.cmd, []string{"test@example.test"}) })
				return e
			})
			if cli.ExitCodeFor(err) != tc.exit || stderr != "" || strings.Contains(stdout+fmt.Sprint(err), "private") {
				t.Fatalf("unexpected streams or exit code %d", cli.ExitCodeFor(err))
			}
			if tc.exit != 0 {
				if stdout != "" {
					t.Fatal("unexpected success output")
				}
				return
			}
			if !json.Valid([]byte(stdout)) || (receipts[tc.path] != "" && receipts[tc.path] != stdout) {
				t.Fatal("inconsistent receipt")
			}
			receipts[tc.path] = stdout
		})
	}
}

func TestPublicAccountRejectsCredentialsBeforeReading(t *testing.T) {
	stub := covSetupCli5(t)
	flagServer = strings.Replace(stub.URL(), "://", "://private:private@", 1)
	covSetFlagCli5(t, initCmd, "email", "test@example.test")
	covSetFlagCli5(t, initCmd, "name", "Test User")
	covSetFlagCli5(t, initCmd, "password-stdin", "true")
	covSetFlagCli5(t, authSignupCmd, "full-name", "Test User")
	for _, cmd := range []*cobra.Command{authSignupCmd, authResetCmd, initCmd, authForgotCmd, systemSetupStatusCmd} {
		r := strings.NewReader("password\npassword\n")
		cmd.SetIn(r)
		t.Cleanup(func() { cmd.SetIn(nil) })
		var err error
		out := covCaptureAll(t, func() { err = cmd.RunE(cmd, []string{"test@example.test"}) })
		if err == nil || strings.Contains(err.Error()+out, "private") || r.Len() != int(r.Size()) {
			t.Fatalf("unsafe server handling for %s", cmd.Name())
		}
	}
	if len(stub.Calls()) != 0 {
		t.Fatal("unexpected request")
	}
}

func TestPublicAccountPasswordLimits(t *testing.T) {
	for _, tc := range []struct {
		password string
		valid    bool
	}{
		{"éééé", false}, {"12345678", true}, {strings.Repeat("é", 36), true}, {strings.Repeat("é", 36) + "a", false},
	} {
		if (checkAccountPassword(tc.password) == nil) != tc.valid {
			t.Error("wrong password limit")
		}
	}
}
