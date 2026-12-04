package main

// `crewship crew volumes prune --orphaned [--dry-run]` — remove crew home and
// tools volumes whose crew is gone, backed by
// POST /api/v1/admin/instance/crew-volumes/prune (instance admins).
//
// The server's cleanup controller removes a labelled crew volume by itself
// 24 hours after its crew is deleted or disappears. A volume from an older
// install has no owner labels, so it only appears in the preview. The
// command always asks the server for a dry run first, prints what would go
// and removes only after a yes (or --yes).

import (
	"encoding/json"
	"errors"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

type crewVolumePruneItem struct {
	Name       string `json:"name" yaml:"name"`
	CreatedAt  string `json:"created_at,omitempty" yaml:"created_at,omitempty"`
	InstanceID string `json:"instance_id,omitempty" yaml:"instance_id,omitempty"`
	CrewID     string `json:"crew_id" yaml:"crew_id"`
	Kind       string `json:"kind" yaml:"kind"`
	Labelled   bool   `json:"labelled" yaml:"labelled"`
	InUse      bool   `json:"in_use" yaml:"in_use"`
	Reason     string `json:"reason" yaml:"reason"`
	Action     string `json:"action" yaml:"action"`
}

type crewVolumePruneResult struct {
	DryRun                   bool                  `json:"dry_run" yaml:"dry_run"`
	Prefix                   string                `json:"prefix" yaml:"prefix"`
	Scanned                  int                   `json:"scanned" yaml:"scanned"`
	Items                    []crewVolumePruneItem `json:"items" yaml:"items"`
	SkippedLiveCrew          int                   `json:"skipped_live_crew" yaml:"skipped_live_crew"`
	SkippedOtherInstallation int                   `json:"skipped_other_installation" yaml:"skipped_other_installation"`
}

type crewVolumePruneBatch struct {
	Orphaned bool                                 `json:"orphaned" yaml:"orphaned"`
	DryRun   bool                                 `json:"dry_run" yaml:"dry_run"`
	Targets  []resourcelifecycle.CrewVolumeTarget `json:"targets" yaml:"targets"`
}

const crewVolumesPrunePath = "/api/v1/admin/instance/crew-volumes/prune"

var crewVolumesCmd = &cobra.Command{
	Use:   "volumes",
	Short: "Manage crews' persistent home and tools volumes",
}

var crewVolumesPruneCmd = &cobra.Command{
	Use:   "prune --orphaned",
	Short: "Remove home and tools volumes whose crew is gone (instance admin)",
	Long: `Remove the home and tools volumes of crews that no longer exist on this
server: crews with no row in its database (after a restore, reset or reseed)
and deleted crews. Volumes of live crews, volumes labelled for another
installation and volumes a container still uses are never removed.

The server removes labelled volumes by itself 24 hours after their crew is
gone. Volumes created by older versions without owner labels are listed
with the action kept_unverified.

The command asks the server for a dry run first and lists what would be
removed. --dry-run stops there; otherwise it asks before removing (--yes skips
the question).`,
	Example: `  crewship crew volumes prune --orphaned --dry-run
  crewship crew volumes prune --orphaned
  crewship crew volumes prune --orphaned --yes --format json`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		orphaned, _ := cmd.Flags().GetBool("orphaned")
		if !orphaned {
			return fmt.Errorf("--orphaned is required: it is the only selection prune has")
		}
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		if err := requireAuth(); err != nil {
			return err
		}
		client := newAPIClient()
		var preview crewVolumePruneResult
		if err := postJSON(client, crewVolumesPrunePath, map[string]any{"orphaned": true, "dry_run": true}, &preview); err != nil {
			return err
		}
		var targets []resourcelifecycle.CrewVolumeTarget
		for _, it := range preview.Items {
			if it.Action == "would_remove" && it.Labelled && it.CreatedAt != "" {
				targets = append(targets, resourcelifecycle.CrewVolumeTarget{Name: it.Name, CreatedAt: it.CreatedAt})
			}
		}
		if dryRun || len(targets) == 0 {
			return printCrewVolumePrune(cmd, preview)
		}
		if resolvedFormatter(cmd).RoutesToHuman() {
			if err := printCrewVolumePrune(cmd, preview); err != nil {
				return err
			}
		}
		batches, err := crewVolumePruneBatches(targets)
		if err != nil {
			return err
		}
		if err := confirmAction(cmd, fmt.Sprintf("Remove %d crew volume(s)? Their contents cannot be recovered.", len(targets))); err != nil {
			return err
		}
		var done crewVolumePruneResult
		for i, batch := range batches {
			var result crewVolumePruneResult
			if err := postJSON(client, crewVolumesPrunePath, batch, &result); err != nil {
				err = fmt.Errorf("prune batch %d of %d: %w", i+1, len(batches), err)
				if i > 0 {
					return errors.Join(err, printCrewVolumePrune(cmd, done))
				}
				return err
			}
			if i == 0 {
				done = result
				continue
			}
			done.Items = append(done.Items, result.Items...)
			done.SkippedLiveCrew += result.SkippedLiveCrew
			done.SkippedOtherInstallation += result.SkippedOtherInstallation
		}
		return printCrewVolumePrune(cmd, done)
	},
}

// crewVolumePruneBatches partitions the original selection by encoded byte
// size. The CLI asks for confirmation once and never expands that selection.
func crewVolumePruneBatches(targets []resourcelifecycle.CrewVolumeTarget) ([]crewVolumePruneBatch, error) {
	header := crewVolumePruneBatch{Orphaned: true, Targets: []resourcelifecycle.CrewVolumeTarget{}}
	empty, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	var batches []crewVolumePruneBatch
	start, size := 0, len(empty)
	for i, target := range targets {
		encoded, err := json.Marshal(target)
		if err != nil {
			return nil, err
		}
		if len(empty)+len(encoded) > resourcelifecycle.CrewVolumePruneRequestMaxBytes {
			return nil, fmt.Errorf("prune target %d exceeds the API request limit", i+1)
		}
		extra := len(encoded)
		if i > start {
			extra++ // comma between targets
		}
		if size+extra > resourcelifecycle.CrewVolumePruneRequestMaxBytes {
			batches = append(batches, crewVolumePruneBatch{Orphaned: true, Targets: targets[start:i]})
			start, size, extra = i, len(empty), len(encoded)
		}
		size += extra
	}
	if start < len(targets) {
		batches = append(batches, crewVolumePruneBatch{Orphaned: true, Targets: targets[start:]})
	}
	return batches, nil
}

func printCrewVolumePrune(cmd *cobra.Command, res crewVolumePruneResult) error {
	return resolvedFormatter(cmd).AutoHuman(res, func() {
		w := cmd.OutOrStdout()
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "VOLUME\tCREW\tKIND\tLABELLED\tREASON\tACTION")
		for _, it := range res.Items {
			labelled := "no"
			if it.Labelled {
				labelled = "yes"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", it.Name, it.CrewID, it.Kind, labelled, it.Reason, it.Action)
		}
		_ = tw.Flush()
		counts := map[string]int{}
		for _, it := range res.Items {
			counts[it.Action]++
		}
		fmt.Fprintf(w, "\nScanned %d crew volume(s): %d would be removed, %d removed, %d in use, %d unverified, %d busy, %d failed; kept %d of live crews and %d of other installations.\n",
			res.Scanned, counts["would_remove"], counts["removed"], counts["kept_in_use"], counts["kept_unverified"], counts["kept_busy"], counts["failed"], res.SkippedLiveCrew, res.SkippedOtherInstallation)
	})
}

func init() {
	f := crewVolumesPruneCmd.Flags()
	f.Bool("orphaned", false, "Select volumes whose crew has no row or is deleted (required)")
	f.Bool("dry-run", false, "Only list what would be removed")
	f.BoolP("yes", "y", false, "Skip the confirmation")
	crewVolumesCmd.AddCommand(crewVolumesPruneCmd)
	crewCmd.AddCommand(crewVolumesCmd)
}
