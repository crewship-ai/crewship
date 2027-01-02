package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// inboxScenarioCmd runs one versioned development demo scenario through
// POST /api/v1/demo/scenarios. The server registers the route only in an
// explicitly enabled development installation and chooses every actor and
// target itself; the command sends nothing but the key and version.
var inboxScenarioCmd = &cobra.Command{
	Use:   "scenario <key>",
	Short: "Run one development demo inbox scenario",
	Long: `Run one versioned demo scenario in an explicitly enabled development
installation. The server selects the affected resources and creates the
matching inbox item, or reports the one that already exists.

The route exists only when the server starts with CREWSHIP_ENV=dev (or
development), CREWSHIP_DEMO_SCENARIOS=1 and CREWSHIP_DEMO_WORKSPACE_ID set to
the active workspace. Anywhere else the command fails with HTTP 404.

Workspace owners with workspace administration scope may run it. The
backup_incident, provider_login and system_notice scenarios also require
instance administration.

A model-backed scenario can report PENDING while its assignment runs. Repeat
the same command to read its result.

Examples:
  crewship inbox scenario missed_schedule
  crewship inbox scenario custom --version 2
  crewship inbox scenario digest --format json`,
	Args: cobra.ExactArgs(1),
	RunE: runInboxScenario,
}

type inboxScenarioResult struct {
	Key     string `json:"key" yaml:"key"`
	Status  string `json:"status" yaml:"status"`
	ID      string `json:"id,omitempty" yaml:"id,omitempty"`
	Started string `json:"started,omitempty" yaml:"started,omitempty"`
}

func runInboxScenario(cmd *cobra.Command, args []string) error {
	key := strings.TrimSpace(args[0])
	if key == "" {
		return fmt.Errorf("scenario key is required")
	}
	version, err := cmd.Flags().GetInt("version")
	if err != nil {
		return err
	}
	if version < 1 {
		return fmt.Errorf("--version must be 1 or greater")
	}
	if err := requireAuth(); err != nil {
		return err
	}
	if err := requireWorkspace(); err != nil {
		return err
	}
	client := newAPIClient()
	resp, err := client.Post("/api/v1/demo/scenarios", map[string]any{"key": key, "version": version})
	if err != nil {
		return err
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	var result inboxScenarioResult
	if err := cli.ReadJSON(resp, &result); err != nil {
		return err
	}
	f := newFormatter()
	if f.Format == "quiet" {
		return nil
	}
	return f.AutoHuman(result, func() {
		switch {
		case result.Status == "PENDING":
			fmt.Printf("%s %s: still running, repeat the same command for the result\n", result.Key, result.Status)
		case result.ID != "":
			fmt.Printf("%s %s %s\n", result.Key, result.Status, result.ID)
		default:
			fmt.Printf("%s %s\n", result.Key, result.Status)
		}
	})
}

func init() {
	inboxScenarioCmd.Flags().Int("version", 1, "Scenario version; custom also accepts 2")
	inboxCmd.AddCommand(inboxScenarioCmd)
}
