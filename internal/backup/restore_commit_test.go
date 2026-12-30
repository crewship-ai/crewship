package backup

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// database/sql rolls a cancelled transaction back by itself. When that comes
// before Commit, the answer still has to say that the restore was cancelled.
func TestCommitRestoreNamesTheCancellation(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(t.Context())
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := tx.ExecContext(t.Context(), `SELECT 1`); errors.Is(err, sql.ErrTxDone) {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the transaction was not rolled back: %v", err)
		}
	}
	if err := commitRestore(ctx, tx); !errors.Is(err, context.Canceled) || !errors.Is(err, sql.ErrTxDone) {
		t.Errorf("a cancelled restore: %v", err)
	}
	if tx, err = db.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := commitRestore(t.Context(), tx); err != nil {
		t.Errorf("a whole restore: %v", err)
	}
}
