package main

import (
	"errors"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// newArtifactTaskCommand ticks a task of an App off:
//
//	page artifact task set <slug> <block> <task>   PUT …/artifact/tasks/{block}/{task}
func newArtifactTaskCommand() *cobra.Command {
	task := &cobra.Command{Use: "task", Short: "Tick off tasks of an App made of blocks (owner or Edit)"}
	set := &cobra.Command{Use: "set <slug> <block> <task>", Args: cobra.ExactArgs(3), Short: "Mark one task as done, or as not done", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("version")
		done, _ := cmd.Flags().GetBool("done")
		if version < 1 || version > artifacts.MaxDataVersion || !cmd.Flags().Changed("done") {
			return errors.New("--version (the shared or the latest code version) and --done are required; --done=false marks the task as not done")
		}
		return artifactCLIRequest(cmd, http.MethodPut, "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/tasks/"+pagePathEscape(args[1])+"/"+pagePathEscape(args[2]), map[string]any{"version": version, "done": done})
	}}
	set.Example = "  crewship page artifact task set garden to-do plant-hedge --version 3 --done"
	set.Flags().Int64("version", 0, "Shared or latest code version that has the block (required)")
	set.Flags().Bool("done", false, "Whether the task is done (required)")
	task.AddCommand(set)
	return task
}
