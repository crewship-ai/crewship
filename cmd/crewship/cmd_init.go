package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/crewship-ai/crewship/internal/cli"
)

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize Crewship with the first admin user",
	Long: `Create the first admin user on a fresh Crewship instance.

This command only works on an empty database (no existing users).
It creates an admin user with OWNER role. Use the hidden password prompt
or --password-stdin. The legacy --password option exposes shell history.

Example:
  crewship init --server http://localhost:8080 \
    --email admin@crewship.ai --name "Pavel Srba"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		serverURL := cli.EffectiveServer(flagServer, flagProfile, cliCfg)
		email, _ := cmd.Flags().GetString("email")
		name, _ := cmd.Flags().GetString("name")
		passwordFlag, _ := cmd.Flags().GetString("password")
		passwordStdin, _ := cmd.Flags().GetBool("password-stdin")

		if serverURL == "" {
			return fmt.Errorf("profile %q has no server URL; use --server or configure the profile", cli.ActiveProfileName(flagProfile, cliCfg))
		}
		if email == "" {
			return fmt.Errorf("--email is required")
		}
		if name == "" {
			return fmt.Errorf("--name is required")
		}

		if err := checkAccountServer(cmd, serverURL); err != nil {
			return err
		}
		password, _, err := resolvePasswordInput(passwordFlag, passwordStdin, cmd.InOrStdin())
		if err != nil {
			return err
		}
		if password == "" {
			fmt.Fprint(cmd.ErrOrStderr(), "Password (min 8 chars): ")
			passwordBytes, err := term.ReadPassword(int(syscall.Stdin))
			if err != nil {
				return fmt.Errorf("read password: %w", err)
			}
			password = string(passwordBytes)
			fmt.Fprintln(cmd.ErrOrStderr())
		}

		if err := checkAccountPassword(password); err != nil {
			return err
		}

		setupFile, _ := cmd.Flags().GetString("setup-token-file")
		code, err := bootstrapCodeForServer(serverURL, setupFile)
		if err != nil {
			return err
		}
		if code == "" && term.IsTerminal(int(syscall.Stdin)) {
			fmt.Fprint(cmd.ErrOrStderr(), "Setup code from the server's bootstrap-token file: ")
			input, err := term.ReadPassword(int(syscall.Stdin))
			fmt.Fprintln(cmd.ErrOrStderr())
			if err != nil {
				return fmt.Errorf("read setup code: %w", err)
			}
			code, err = parseBootstrapCode(input)
			if err != nil {
				return err
			}
		}
		resp, err := postBootstrap(cmd.Context(), serverURL, code, map[string]string{
			"email":     email,
			"full_name": name,
			"password":  password,
		})
		if err != nil {
			return cli.WithExitCode(errors.New("bootstrap request failed"), cli.ExitCodeFor(err))
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			reason := "bootstrap request failed"
			if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusGone {
				reason = "instance already initialized"
			}
			if resp.StatusCode == http.StatusForbidden {
				reason = setupCodeRefused(code != "")
			}
			return cli.WithExitCode(fmt.Errorf("%s (HTTP %d)", reason, resp.StatusCode), (&cli.APIError{Status: resp.StatusCode}).ExitCode())
		}

		var result struct {
			UserID      string `json:"user_id" yaml:"user_id"`
			Email       string `json:"email" yaml:"email"`
			WorkspaceID string `json:"workspace_id" yaml:"workspace_id"`
			CLIToken    string `json:"cli_token" yaml:"cli_token"`
		}
		if err := cli.ReadJSON(resp, &result); err != nil || result.UserID == "" {
			return errors.New("invalid bootstrap response")
		}

		f := resolvedFormatter(cmd)
		if !f.RoutesToHuman() {
			// Only the interactive instructions include the one-time token.
			return f.Machine(struct {
				UserID      string `json:"user_id" yaml:"user_id"`
				Email       string `json:"email" yaml:"email"`
				WorkspaceID string `json:"workspace_id" yaml:"workspace_id"`
			}{result.UserID, result.Email, result.WorkspaceID})
		}
		if f.Format == "quiet" {
			_, err := fmt.Fprintln(f.Writer, result.UserID)
			return err
		}
		cli.PrintSuccess("Crewship initialized!")
		fmt.Fprintf(os.Stderr, "\n")
		fmt.Fprintf(os.Stderr, "  Admin:     %s\n", result.Email)
		fmt.Fprintf(os.Stderr, "  Workspace: %s\n", result.WorkspaceID)
		if term.IsTerminal(int(os.Stderr.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) && result.CLIToken != "" {
			fmt.Fprintf(os.Stderr, "  CLI Token: %s\n", result.CLIToken)
		}
		quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
		fmt.Fprintf(os.Stderr, "\nSign in with crewship login --server %s --email %s\n", quote(serverURL), quote(email))
		return nil
	},
}

func init() {
	initCmd.Flags().String("setup-token-file", "", setupTokenUsage)
	initCmd.Flags().String("email", "", "Admin email address (required)")
	initCmd.Flags().String("name", "", "Admin full name (required)")
	initCmd.Flags().String("password", "", "Admin password (leaks to shell history; prefer --password-stdin in CI)")
	initCmd.Flags().Bool("password-stdin", false, "Read admin password from stdin (preferred for CI / scripts — avoids argv leak)")
}
