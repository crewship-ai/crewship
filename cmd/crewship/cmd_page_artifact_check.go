package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

type appCheckReport struct {
	OK       bool             `json:"ok" yaml:"ok"`
	Errors   []appkit.Problem `json:"errors" yaml:"errors"`
	Warnings []appkit.Problem `json:"warnings" yaml:"warnings"`
	// More counts the errors left out of Errors.
	More int `json:"more,omitempty" yaml:"more,omitempty"`
}

// newArtifactCheckCommand runs the server's own check on a local folder. It
// neither signs in nor writes, so an author can repeat it while editing.
func newArtifactCheckCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "check <folder>", Args: cobra.ExactArgs(1), Short: "Check the app.json of a local folder before saving it", RunE: func(cmd *cobra.Command, args []string) error {
		result, err := checkAppFolder(args[0])
		if err != nil {
			return cli.WithExitCode(err, cli.ExitValidation)
		}
		report := appCheckReport{OK: len(result.Errors) == 0, Errors: result.Errors, Warnings: result.Warnings, More: result.More}
		if report.Errors == nil {
			report.Errors = []appkit.Problem{}
		}
		if report.Warnings == nil {
			report.Warnings = []appkit.Problem{}
		}
		formatter := resolvedFormatter(cmd)
		formatter.Writer = cmd.OutOrStdout()
		switch formatter.Format {
		case "json", "yaml", "ndjson":
			raw, err := json.Marshal(report)
			if err != nil {
				return err
			}
			if err = pageEmitMachine(formatter, raw, "{}"); err != nil {
				return err
			}
		case "quiet":
		default:
			for _, p := range report.Errors {
				fmt.Fprintf(formatter.Writer, "error    %s\n", p)
			}
			if result.More > 0 {
				fmt.Fprintf(formatter.Writer, "error    and %d more\n", result.More)
			}
			for _, p := range report.Warnings {
				fmt.Fprintf(formatter.Writer, "warning  %s\n", p)
			}
			if report.OK {
				fmt.Fprintln(formatter.Writer, "app.json is valid")
			}
		}
		if !report.OK {
			return cli.WithExitCode(fmt.Errorf("app.json has %d errors", len(result.Errors)+result.More), cli.ExitValidation)
		}
		return nil
	}}
	cmd.Example = "  crewship page artifact check ./sales-overview"
	return cmd
}

func checkAppFolder(folder string) (appkit.Result, error) {
	// A root keeps every look-up inside the folder, links included.
	root, err := os.OpenRoot(folder)
	if err != nil {
		return appkit.Result{}, err
	}
	defer root.Close()
	files := map[string]artifacts.VersionFile{}
	for _, name := range []string{appkit.EntryPoint, "dashboard.json", artifacts.InteractiveMarkerPath, "deck.json", "index.html"} {
		f, err := root.Open(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return appkit.Result{}, err
		}
		content, err := io.ReadAll(io.LimitReader(f, appkit.MaxBytes+1))
		f.Close()
		if err != nil {
			return appkit.Result{}, err
		}
		files[name] = artifacts.VersionFile{Content: content, MediaType: "application/json"}
	}
	// A page the App offers as a download is an attached file, not a source.
	if slices.ContainsFunc(appkit.Files(files[appkit.EntryPoint].Content).Files, func(f appkit.FileRef) bool { return f.Path == "index.html" }) {
		delete(files, "index.html")
	}
	if _, ok := files[appkit.EntryPoint]; !ok {
		return appkit.Result{}, fmt.Errorf("%s has no app.json", strings.TrimSuffix(folder, "/"))
	}
	result := appkit.CheckFiles(files)
	result.Warnings = append(result.Warnings, result.MissingWarnings(func(name string) bool {
		info, err := root.Lstat(name)
		return err == nil && info.Mode().IsRegular()
	})...)
	return result, nil
}
