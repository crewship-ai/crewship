//go:build !clionly

package main

// `crewship admin attachments migrate-chat` — copy the current workspace's
// chat attachments uploaded before the attachment store out of the agents'
// output folders.
//
//	POST /api/v1/admin/attachments/chat-blob-migration
//
// A dry run is the default, on the server and here: it reads and checks every
// file and writes nothing. --apply copies. The files in the agents' folders
// stay where they are either way.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type chatBlobMigrationRow struct {
	ID     string `json:"id" yaml:"id"`
	ChatID string `json:"chat_id" yaml:"chat_id"`
	Reason string `json:"reason" yaml:"reason"`
}

type chatBlobMigrationResult struct {
	DryRun     bool                   `json:"dry_run" yaml:"dry_run"`
	Examined   int                    `json:"examined" yaml:"examined"`
	Moved      int                    `json:"moved" yaml:"moved"`
	WouldMove  int                    `json:"would_move" yaml:"would_move"`
	Skipped    map[string]int         `json:"skipped" yaml:"skipped"`
	Remaining  int                    `json:"remaining" yaml:"remaining"`
	NextAfter  string                 `json:"next_after" yaml:"next_after"`
	Rows       []chatBlobMigrationRow `json:"rows" yaml:"rows"`
	DurationMs int64                  `json:"duration_ms" yaml:"duration_ms"`
}

var adminAttachmentsCmd = &cobra.Command{
	Use:   "attachments",
	Short: "Maintain the workspace's attachments",
}

var adminAttachmentsMigrateChatCmd = &cobra.Command{
	Use:   "migrate-chat",
	Short: "Copy older chat attachments out of the agents' output folders",
	Long: `Copy the current workspace's older chat attachments into the attachment store.

Chat attachments uploaded before the attachment store live in the agent's
output folder, which every agent of the crew can read. This copies them into
the store, a batch at a time, oldest first. A file moves only when it still has
the size and SHA-256 recorded at upload and its copy reads back the same; the
rest are listed with the reason. The files in the agents' folders stay where
they are.

Without --apply nothing is written: every file is read and checked exactly as
a real run would.

Examples:
  crewship admin attachments migrate-chat
  crewship admin attachments migrate-chat --apply --limit 200`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		apply, _ := cmd.Flags().GetBool("apply")
		limit, _ := cmd.Flags().GetInt("limit")
		after, _ := cmd.Flags().GetString("after")
		timeout, _ := cmd.Flags().GetDuration("timeout")
		q := url.Values{}
		q.Set("dry_run", strconv.FormatBool(!apply))
		q.Set("limit", strconv.Itoa(limit))
		if after != "" {
			q.Set("after", after)
		}
		resp, err := newAPIClient().WithTimeout(timeout).Post("/api/v1/admin/attachments/chat-blob-migration?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out chatBlobMigrationResult
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		return resolvedFormatter(cmd).AutoHuman(out, func() { printChatBlobMigration(out) })
	},
}

func printChatBlobMigration(out chatBlobMigrationResult) {
	took := (time.Duration(out.DurationMs) * time.Millisecond).Round(time.Millisecond)
	if out.DryRun {
		cli.PrintWarning(fmt.Sprintf("Dry run: %d of %d examined attachment(s) would be copied; nothing was written (%s).", out.WouldMove, out.Examined, took))
	} else {
		cli.PrintSuccess(fmt.Sprintf("Copied %d of %d examined attachment(s) (%s).", out.Moved, out.Examined, took))
	}
	if len(out.Skipped) > 0 {
		reasons := make([]string, 0, len(out.Skipped))
		for r := range out.Skipped {
			reasons = append(reasons, r)
		}
		sort.Strings(reasons)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "LEFT AS IS\tCOUNT")
		for _, r := range reasons {
			fmt.Fprintf(w, "%s\t%d\n", r, out.Skipped[r])
		}
		if err := w.Flush(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
		}
	}
	fmt.Printf("%d older chat attachment(s) remain in the agents' folders.\n", out.Remaining)
	if out.NextAfter != "" {
		fmt.Printf("The batch was full. Continue behind it with --after %s\n", out.NextAfter)
	}
}

func init() {
	adminAttachmentsMigrateChatCmd.Flags().Bool("apply", false, "Copy the attachments; without it nothing is written")
	adminAttachmentsMigrateChatCmd.Flags().Int("limit", 100, "Attachments to examine in this run (1-500)")
	adminAttachmentsMigrateChatCmd.Flags().String("after", "", "Start behind this attachment id (next_after of the previous run)")
	adminAttachmentsMigrateChatCmd.Flags().Duration("timeout", 10*time.Minute, "How long to wait for the batch")
	adminAttachmentsCmd.AddCommand(adminAttachmentsMigrateChatCmd)
	adminCmd.AddCommand(adminAttachmentsCmd)
}
