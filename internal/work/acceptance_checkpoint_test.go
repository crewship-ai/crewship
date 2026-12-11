package work

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

// The daemon's checkpointer exists so that no request pays to fold the WAL
// back. The acceptance handle has the tightest deadline of all, so it must not
// pay either — but only for as long as that checkpointer really runs.
func TestAcceptor_LeavesTheWALToARunningCheckpointer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accept.db")
	main, err := database.Open("file:"+path, database.WithManagedWAL())
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	if _, err := main.Exec(`CREATE TABLE filler (b BLOB); CREATE TABLE accepted (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := database.Checkpoint(t.Context(), main, database.CheckpointTruncate); err != nil {
		t.Fatal(err)
	}

	// An acceptor opened before the checkpointer starts has to notice it.
	acc, err := OpenAcceptor(path, DefaultAcceptanceBudget)
	if err != nil {
		t.Fatal(err)
	}
	defer acc.Close()

	// foldedByAcceptance pushes the WAL past SQLite's 1000-frame default through
	// the main handle, which never checkpoints inline, then commits one
	// acceptance. The database file only grows when frames are folded back.
	foldedByAcceptance := func() bool {
		t.Helper()
		if _, err := main.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 1500)
			INSERT INTO filler SELECT zeroblob(3500) FROM n`); err != nil {
			t.Fatal(err)
		}
		before := fileSize(t, path)
		if err := acc.Do(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO accepted VALUES (1)`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return fileSize(t, path) != before
	}

	if !foldedByAcceptance() {
		t.Fatal("no checkpointer runs, so the acceptance handle must keep SQLite's own autocheckpoint")
	}

	// The long interval keeps the loop alive without a tick, so any folding
	// seen while it runs was done by the acceptance commit.
	stop := database.StartCheckpointerAsync(main, logger, database.CheckpointerConfig{Interval: time.Hour})
	defer stop()
	if foldedByAcceptance() {
		t.Error("an acceptance commit folded the WAL back inline while the checkpointer was running")
	}

	stop()
	if !foldedByAcceptance() {
		t.Error("the checkpointer stopped and the acceptance handle left the WAL unattended")
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}
