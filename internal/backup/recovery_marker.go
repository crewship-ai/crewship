package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

// RecoveryIncompleteMarker is the file `crewship recover` keeps in the data
// directory while it writes into it (without --force). It is removed as the
// recovery's last step; while it exists, `crewship start` refuses the
// directory (CheckRecoveryIncomplete).
const RecoveryIncompleteMarker = "recovery-incomplete"

// afterRecoveryHeld is a test seam: called by RecoverInstance right after the
// landed database is held, to fail a recovery part way.
var afterRecoveryHeld func() error

// ErrRecoveryIncomplete: the data directory holds a recovery that did not
// finish.
var ErrRecoveryIncomplete = errors.New("backup: the data directory holds an unfinished recovery")

// CheckRecoveryIncomplete refuses a data directory that `crewship recover`
// did not finish writing. Its database can be the source's raw snapshot, with
// sign-in sessions, schedules, webhooks and queued work as they were on the
// source, so a server must not boot from it.
func CheckRecoveryIncomplete(dataDir string) error {
	marker := filepath.Join(dataDir, RecoveryIncompleteMarker)
	if _, err := os.Lstat(marker); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("check for an unfinished recovery (%s): %w", marker, err)
	}
	return fmt.Errorf("%w: `crewship recover` did not finish writing %s (marker %s). The database there may be the backup's unprocessed snapshot, with the source's sessions, schedules and webhooks still live, so the server will not start from it. Move the directory aside and run `crewship recover` again into an empty --data-dir. Delete the marker only if you know that recovery finished",
		ErrRecoveryIncomplete, dataDir, marker)
}

// writeRecoveryMarker records, durably, that a recovery is writing into
// root's directory.
func writeRecoveryMarker(root *os.Root, bundle string) error {
	body := strings.Join([]string{
		"crewship recover is writing this data directory, or stopped before it finished.",
		"crewship start refuses to run while this file exists.",
		"bundle: " + strings.NewReplacer("\n", " ", "\r", " ", "\x00", " ").Replace(bundle),
		"started: " + time.Now().UTC().Format(time.RFC3339),
		"",
	}, "\n")
	if err := memory.WriteFileDurableRootExactMode(root, RecoveryIncompleteMarker, []byte(body), 0o600); err != nil {
		return fmt.Errorf("backup: write the recovery-incomplete marker: %w", err)
	}
	return nil
}

// removeRecoveryMarker removes the marker and makes the removal durable.
func removeRecoveryMarker(root *os.Root) error {
	if err := root.Remove(RecoveryIncompleteMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	err = dir.Sync()
	return errors.Join(err, dir.Close())
}

// holdLandedDatabase sets the recovery holds in the database the payload just
// landed, before migrations and runtime resets run. The source's own holds
// are dropped first (they described the source's state). A schema without
// instance_holds cannot be held here; the recovery-incomplete marker still
// stops a server from booting it.
func holdLandedDatabase(ctx context.Context, rep *RecoverReport, dataDir string) (retErr error) {
	db, err := database.Open("file:" + filepath.Join(dataDir, "crewship.db"))
	if err != nil {
		return fmt.Errorf("backup: open restored database: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	res, err := db.ExecContext(ctx, `DELETE FROM instance_holds`)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil
		}
		return fmt.Errorf("backup: reset old holds: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		rep.RuntimeReset = append(rep.RuntimeReset, fmt.Sprintf("old holds (%d)", n))
	}
	if err := quiesce.SetHolds(ctx, db, recoveredHolds(ctx, db.DB)); err != nil {
		return fmt.Errorf("backup: hold the recovered instance: %w", err)
	}
	return nil
}
