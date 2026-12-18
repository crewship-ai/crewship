package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

const diagnosticsPath = "/api/v1/admin/instance/diagnostics"

type reportingStatus struct {
	Configured bool   `json:"configured" yaml:"configured"`
	Consent    string `json:"consent" yaml:"consent"`
	Active     bool   `json:"active" yaml:"active"`
}

func diagnosticsSetting(cmd *cobra.Command, _ []string) error {
	client, err := requireAuthInstance()
	if err != nil {
		return err
	}
	var out reportingStatus
	switch cmd.Name() {
	case "on", "off":
		err = putJSON(client.WithContext(cmd.Context()), diagnosticsPath, map[string]bool{"enabled": cmd.Name() == "on"}, &out)
	default:
		err = getJSON(client.WithContext(cmd.Context()), diagnosticsPath, &out)
	}
	if err != nil {
		return err
	}
	return resolvedFormatter(cmd).AutoHuman(out, func() {
		w := cmd.OutOrStdout()
		fmt.Fprintf(w, "Customer Sentry configured: %t\nConsent: %s\nReporting active: %t\n", out.Configured, out.Consent, out.Active)
		fmt.Fprintln(w, "Panic counts stay in memory until restart. Support files are never uploaded automatically.")
		fmt.Fprintln(w, "To report future server panics to your own Sentry, configure CREWSHIP_SENTRY_DSN on the daemon, restart and run crewship diagnostics on. Disable immediately with crewship diagnostics off.")
	})
}

func diagnosticsPreview(cmd *cobra.Command, args []string) error {
	client, err := requireAuthInstance()
	if err != nil {
		return err
	}
	var out struct {
		Preview string `json:"preview" yaml:"preview"`
	}
	if err := getJSON(client.WithContext(cmd.Context()), diagnosticsPath+"/preview", &out); err != nil {
		return err
	}
	if len(out.Preview) > 16384 {
		return errors.New("invalid diagnostics preview")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out.Preview), &payload); err != nil || payload == nil {
		return errors.New("invalid diagnostics preview")
	}
	var writeErr error
	formatter := resolvedFormatter(cmd)
	formatter.Writer = cmd.OutOrStdout()
	if err := formatter.AutoHuman(payload, func() {
		_, writeErr = fmt.Fprint(cmd.OutOrStdout(), out.Preview)
	}); err != nil {
		return err
	}
	if writeErr != nil || len(args) == 0 {
		return writeErr
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Save this exact JSON locally? Share only through a private channel. Type yes to save: ")
	answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil || strings.TrimSpace(answer) != "yes" {
		return errors.New("export cancelled")
	}
	return saveDiagnostics(args[0], out.Preview)
}

func saveDiagnostics(path, preview string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(preview)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func init() {
	cmd := &cobra.Command{
		Use: "diagnostics", Short: "Inspect the running instance and manage optional server panic reports",
		Long: "Instance administrators only. Preview a local support file or manage future HTTP panic codes, area, time, event reference and release sent to your own server-configured Sentry. No history or automatic support uploads.",
		Args: cobra.NoArgs, RunE: diagnosticsSetting,
	}
	cmd.AddCommand(
		&cobra.Command{Use: "status", Short: "Show configuration, consent and active reporting", Args: cobra.NoArgs, RunE: diagnosticsSetting},
		&cobra.Command{Use: "on", Short: "Send future HTTP panic codes, area and version to your configured Sentry", Args: cobra.NoArgs, RunE: diagnosticsSetting},
		&cobra.Command{Use: "off", Short: "Stop server panic reports immediately", Args: cobra.NoArgs, RunE: diagnosticsSetting},
		&cobra.Command{Use: "preview", Short: "Print the support file without saving it", Args: cobra.NoArgs, RunE: diagnosticsPreview},
		&cobra.Command{Use: "export <file>", Short: "Preview and confirm a new local JSON file", Args: cobra.ExactArgs(1), RunE: diagnosticsPreview},
	)
	rootCmd.AddCommand(cmd)
}
