//go:build !clionly

package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/database"
)

var upgradeReportCmd = &cobra.Command{
	Use:   "upgrade-report",
	Short: "Read the saved rc.5 upgrade results and current checks",
	Long: `Show counts of settings protected during the upgrade and remaining differences.
Missing evidence is never reconstructed. Current checks describe this snapshot only.
Reading the report does not consume it. SQLite may update reader coordination
in SHM. Use --offline-copy only for an isolated, checkpointed copy with no sidecars.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		target, err := requirePrivateLocalDB(cmd, "crewship db upgrade-report")
		if err != nil {
			return err
		}
		offline, _ := cmd.Flags().GetBool("offline-copy")
		ctx := cmdContext(cmd)
		db, err := openUpgradeReader(ctx, target.Path, offline)
		if err != nil {
			return err
		}
		defer db.Close()
		report, err := database.ReadUpgradeReport(ctx, db)
		if err != nil {
			return err
		}
		return newFormatter().AutoHuman(report, func() {
			fmt.Println("Upgrade results (only changes with recorded prior state)")
			if len(report.Choices) == 0 {
				fmt.Println("No recorded prior state.")
			}
			for _, row := range report.Choices {
				fmt.Printf("%-26s preserved=%d changed=%d  %s\n", row.Code, row.Preserved, row.Changed, row.Action)
			}
			fmt.Println("Current checks")
			if len(report.Current) == 0 {
				fmt.Println("No current warnings.")
			}
			for _, row := range report.Current {
				fmt.Printf("%-26s %d  %s\n", row.Code, row.Count, row.Action)
			}
		})
	},
}

func init() {
	upgradeReportCmd.Flags().Bool("offline-copy", false, "Read a detached, checkpointed copy with no sidecars as immutable")
	dbCmd.AddCommand(upgradeReportCmd)
}
