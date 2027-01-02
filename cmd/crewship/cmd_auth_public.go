package main

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/crewship-ai/crewship/internal/cli"
)

var authForgotCmd = &cobra.Command{
	Use:   "forgot <email>",
	Short: "Request a password reset email",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := publicAccountClient(cmd)
		if err != nil {
			return err
		}
		return postPublicAccount(cmd, client, "/api/v1/auth/forgot", map[string]string{"email": args[0]}, http.StatusOK,
			"If the account exists and email is configured, check your inbox for a password reset link.")
	},
}

var authResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Reset your password using the one-time token from your reset link",
	Long:  "Enter the one-time token and new password at the hidden prompts, or pipe them on two separate lines in that order.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := publicAccountClient(cmd)
		if err != nil {
			return err
		}
		read := accountSecretReader(cmd)
		token, err := read("Reset token")
		if err != nil {
			return err
		}
		password, err := read("New password")
		if err != nil {
			return err
		}
		if err := checkAccountPassword(password); err != nil {
			return err
		}
		return postPublicAccount(cmd, client, "/api/v1/auth/reset", map[string]string{"token": token, "new_password": password}, http.StatusOK,
			"Password reset. Sign in with your new password.")
	},
}

// Share one buffered reader across both lines so a pipe's second line is not lost.
func accountSecretReader(cmd *cobra.Command) func(string) (string, error) {
	input := cmd.InOrStdin()
	reader := bufio.NewReaderSize(input, 64*1024)
	return func(label string) (string, error) {
		if file, ok := input.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: ", label)
			data, err := term.ReadPassword(int(file.Fd()))
			fmt.Fprintln(cmd.ErrOrStderr())
			if err != nil || len(data) == 0 {
				return "", fmt.Errorf("could not read %s", strings.ToLower(label))
			}
			return string(data), nil
		}
		line, more, err := reader.ReadLine()
		if err != nil || more || len(line) == 0 {
			return "", fmt.Errorf("expected one nonempty line for %s on stdin (under 64 KiB)", strings.ToLower(label))
		}
		return string(line), nil
	}
}

// Never echo free-form responses from an endpoint that receives credentials.
// A signup or recovery request does not reveal whether the account exists.
func postPublicAccount(cmd *cobra.Command, client *cli.Client, path string, body map[string]string, expected int, message string) error {
	resp, err := client.Post(path, body)
	if err != nil {
		return err
	}
	switch {
	case path == "/api/v1/auth/signup" && resp.StatusCode == http.StatusConflict,
		path == "/api/v1/auth/forgot" && resp.StatusCode == http.StatusNotFound:
		resp.Body.Close()
	case resp.StatusCode == expected:
		var reply struct {
			OK bool `json:"ok" yaml:"ok"`
		}
		if err := cli.ReadJSON(resp, &reply); err != nil || !reply.OK {
			return errors.New("account request could not be confirmed")
		}
	default:
		resp.Body.Close()
		reason := "account request was not confirmed"
		switch {
		case resp.StatusCode >= 500:
			reason = "account service unavailable"
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			reason = "use the direct server URL"
		case path == "/api/v1/auth/signup" && resp.StatusCode == http.StatusForbidden:
			reason = "registration is unavailable on this server"
		case path == "/api/v1/auth/reset" && resp.StatusCode == http.StatusBadRequest:
			reason = "check your reset token or request a new link"
		case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
			reason = "invalid account details"
		}
		apiErr := &cli.APIError{Status: resp.StatusCode}
		return cli.WithExitCode(fmt.Errorf("%s (HTTP %d)", reason, resp.StatusCode), apiErr.ExitCode())
	}
	f := resolvedFormatter(cmd)
	if !f.RoutesToHuman() {
		return f.Machine(map[string]any{"ok": true, "status": expected, "message": message})
	}
	if f.Format != "quiet" {
		_, err = fmt.Fprintln(f.Writer, message)
	}
	return err
}

func init() {
	authCmd.AddCommand(authForgotCmd, authResetCmd)
}
