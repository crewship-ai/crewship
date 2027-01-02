//go:build !clionly

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/spf13/cobra"
)

// checkSnapshotOrigin asks for a knowing choice when nothing proves that the
// snapshot is from before an upgrade. An incomplete copy is no choice at all.
func checkSnapshotOrigin(cmd *cobra.Command, dbPath, target string) error {
	name := filepath.Base(target)
	if err := database.SnapshotWhole(target); err != nil {
		return fmt.Errorf("%s is incomplete: %w. It cannot be restored. The database was not changed", name, err)
	}
	doubt := database.SnapshotDoubt(cmdContext(cmd), dbPath, target)
	if doubt == nil {
		return nil
	}
	if chosen, _ := cmd.Flags().GetBool("unknown-origin"); !chosen {
		// A damaged database is no reason to accept a snapshot blindly.
		if damage := database.DatabaseDamage(cmdContext(cmd), dbPath); damage != nil {
			return damagedDatabaseStop(dbPath, damage)
		}
		if database.SaysUnread(doubt) {
			return unreadDatabaseStop(cmdContext(cmd), dbPath, doubt, doubt)
		}
		return fmt.Errorf(`%s is of unknown origin: %w.
A snapshot from the middle of an upgrade does not start under the older version. The database was not changed.
When you know that this is the right one, add --unknown-origin. The restore still makes all its other checks`, name, doubt)
	}
	fmt.Printf("WARNING: %s is of unknown origin: %v.\n", name, doubt)
	return nil
}

func snapshotOrigin(ctx context.Context, dbPath, snapshot string) string {
	if err := database.SnapshotWhole(snapshot); err != nil {
		return "incomplete: " + err.Error() + ". It cannot be restored"
	}
	if doubt := database.SnapshotDoubt(ctx, dbPath, snapshot); doubt != nil {
		return "unknown origin: " + doubt.Error()
	}
	if usual, err := database.DefaultSnapshot(ctx, dbPath); err == nil && usual == snapshot {
		return "from before the last upgrade, used when no name is given"
	}
	return "from before an earlier upgrade"
}

func snapshotChoiceStop(ctx context.Context, dbPath string, snapshots []database.Snapshot, reason error) error {
	var b strings.Builder
	for _, s := range snapshots {
		fmt.Fprintf(&b, "\n  %s\n    v%d → v%d   %s   %s", s.Name, s.FromVersion, s.ToVersion, s.TakenAt.Format(time.RFC3339), snapshotOrigin(ctx, dbPath, s.Path))
	}
	return fmt.Errorf("no snapshot is proven to be from before the last upgrade: %w. The database was not changed.\nName the one to restore:%s", reason, b.String())
}
