package main

import (
	"fmt"
	"net/url"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// `crewship crew home` is the CLI side of the Home folder panel in
// Crew → Environment: what the crew's agents keep in their shared home
// (CLI logins, settings, caches) and whether the last backup captured it.

type crewHomeFolderRow struct {
	Path           string    `json:"path" yaml:"path"`
	SizeBytes      int64     `json:"size_bytes" yaml:"size_bytes"`
	ModifiedAt     time.Time `json:"modified_at" yaml:"modified_at"`
	BackupExcluded bool      `json:"backup_excluded" yaml:"backup_excluded"`
}

type crewHomeView struct {
	Folders          []crewHomeFolderRow `json:"folders" yaml:"folders"`
	FoldersAvailable bool                `json:"folders_available" yaml:"folders_available"`
	FoldersPartial   bool                `json:"folders_partial" yaml:"folders_partial"`
	LatestBackup     *struct {
		CreatedAt    time.Time `json:"created_at" yaml:"created_at"`
		HomeCaptured bool      `json:"home_captured" yaml:"home_captured"`
	} `json:"latest_backup" yaml:"latest_backup"`
	BackupStatus string `json:"backup_status" yaml:"backup_status"`
}

func homeFolderSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

var crewHomeCmd = &cobra.Command{
	Use:   "home <crew>",
	Short: "Show the folders in the crew's shared home and whether the last backup captured them",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/crews/" + url.PathEscape(crewID) + "/home-folders")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var view crewHomeView
		if err := cli.ReadJSON(resp, &view); err != nil {
			return err
		}
		f := resolvedFormatter(cmd)
		if !f.RoutesToHuman() {
			return f.AutoHuman(view, func() {})
		}
		rows := make([][]string, 0, len(view.Folders))
		for _, d := range view.Folders {
			backup := "yes"
			if d.BackupExcluded {
				backup = "no"
			}
			rows = append(rows, []string{d.Path, homeFolderSize(d.SizeBytes), d.ModifiedAt.Local().Format("2006-01-02 15:04"), backup})
		}
		if !view.FoldersAvailable {
			cli.PrintWarning("The crew container is not running, so its home cannot be listed now.")
		} else {
			f.Table([]string{"FOLDER", "SIZE", "MODIFIED", "IN BACKUP"}, rows)
			if view.FoldersPartial {
				cli.PrintWarning("The list is partial: the scan stopped early.")
			}
		}
		switch {
		case view.LatestBackup == nil:
			fmt.Fprintln(cmd.OutOrStdout(), "Latest backup: none")
		case view.LatestBackup.HomeCaptured:
			fmt.Fprintf(cmd.OutOrStdout(), "Latest backup: %s, home included\n", view.LatestBackup.CreatedAt.Local().Format("2006-01-02 15:04"))
		default:
			fmt.Fprintf(cmd.OutOrStdout(), "Latest backup: %s, home NOT included\n", view.LatestBackup.CreatedAt.Local().Format("2006-01-02 15:04"))
		}
		return nil
	},
}

func init() {
	crewCmd.AddCommand(crewHomeCmd)
}
