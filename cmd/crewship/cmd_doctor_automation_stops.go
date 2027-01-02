//go:build !clionly

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/spf13/cobra"
)

func newDoctorAutomationStopsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "automation-stops", Short: "List automations whose routine would stop when a private event starts it (read-only)", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		formatter := resolvedFormatter(cmd)
		limit, _ := cmd.Flags().GetInt("limit")
		if limit < 1 || limit > 1000 {
			return fmt.Errorf("--limit must be between 1 and 1000")
		}
		jsonFlag, _ := cmd.Flags().GetBool("json")
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		db, err := openLocalDBReadOnly(ctx)
		if err != nil {
			return fmt.Errorf("automation_stops_database_unavailable: %w", err)
		}
		defer db.Close()
		report, err := pipeline.AuditStops(ctx, db, limit)
		if err != nil {
			return fmt.Errorf("automation_stops_unavailable: %w", err)
		}
		if jsonFlag {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}
		return formatter.Machine(report)
	}}
	cmd.Flags().Int("limit", 200, "Maximum automations, and pairs of an agent and a routine, to list (1–1000 of each; totals count all)")
	cmd.Flags().Bool("json", false, "Emit the list as JSON")
	return cmd
}

func init() { doctorCmd.AddCommand(newDoctorAutomationStopsCmd()) }
