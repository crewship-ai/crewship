//go:build !clionly

package main

import (
	"context"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

var adminRoutineApprovalsCmd = &cobra.Command{
	Use:   "routine-approvals",
	Short: "List routine versions that need a person's approval and have none",
	Long: `Reads the local database for enabled schedules and webhooks that name a
version of a routine which will be refused, and for live routines that need a
review and were live before Crewship kept approvals. Those keep running; nobody
is known to have approved them, so look at each one. Nothing is changed.

Approve one with: crewship routine approve <slug> --version <n>`,
	Example: "  crewship admin routine-approvals --local",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		db, err := openReadOnlyLocalDB(cmd, "crewship admin routine-approvals", "crewship routine schedules list")
		if err != nil {
			return err
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		gaps, err := pipeline.ApprovalGaps(ctx, db.DB)
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if len(gaps) == 0 {
			fmt.Fprintln(out, "Every routine version in use has the approval it needs.")
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "WORKSPACE\tROUTINE\tVERSION\tKIND\tNAME\tREASON")
		for _, p := range gaps {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n", p.Workspace, p.Routine, p.Version, p.Kind, p.Name, p.Reason)
		}
		return tw.Flush()
	},
}

func init() {
	adminRoutineApprovalsCmd.Flags().Bool("local", false, localOnlyFlagHelp)
	adminCmd.AddCommand(adminRoutineApprovalsCmd)
}
