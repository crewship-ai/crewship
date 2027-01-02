package appengine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The prescan must be a real read transaction: the database runs with
// _txlock=immediate, so an ordinary transaction would take the database-wide
// write lock and an unrelated writer would wait out the busy timeout.
func TestPrescanDoesNotHoldTheWriteLock(t *testing.T) {
	s, db, a, k := fixture(t)
	e := &fakeEngine{}
	imported(t, s, a, k, e)
	for i := 0; i < 5; i++ {
		if _, err := s.Execute(t.Context(), k, bigEdit(i, "v"), a, e); err != nil {
			t.Fatal(err)
		}
	}
	// Reserve the second connection before the scan. SQLite must allow an
	// immediate write, irrespective of how quickly the runner schedules us.
	probe, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if _, err := probe.ExecContext(t.Context(), "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	scanned := false
	s.windowScanned = func(writer bool, _ int64) {
		if writer {
			return
		}
		scanned = true
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		if _, err := probe.ExecContext(ctx, `UPDATE gridcraft_writer_fence SET seq=seq WHERE id=1`); err != nil {
			t.Fatalf("unrelated write during prescan: %v", err)
		}
	}
	late := Request{MutationID: "s2:1", MandateID: "human-import", SessionID: "s2", BaseRev: 1, Generation: 1, Command: Command{Kind: "cell.set", Sheet: "Sheet1", Cell: "Z9", Input: "1"}}
	if _, err := s.Execute(t.Context(), k, late, a, e); err != nil {
		t.Fatalf("stale edit: %v", err)
	}
	if !scanned {
		t.Fatal("stale edit did not exercise the prescan")
	}
}

// Explicit retention that prunes the window after the prescan read it must
// still make the stale edit reread, exactly as without the prescan.
func TestPruneAfterPrescanRequiresSnapshot(t *testing.T) {
	s, db, a, k := fixture(t)
	e := &fakeEngine{}
	imported(t, s, a, k, e)
	for i := 0; i < 10; i++ {
		if _, err := s.Execute(t.Context(), k, bigEdit(i, strings.Repeat("x", 4000)), a, e); err != nil {
			t.Fatal(err)
		}
	}
	fired := false
	var nested error
	s.windowScanned = func(writer bool, _ int64) {
		if writer || fired {
			return
		}
		fired = true
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			nested = err
			return
		}
		defer tx.Rollback()
		if nested = pruneHistory(context.Background(), tx, k.PageID, 10); nested == nil {
			nested = tx.Commit()
		}
	}
	late := Request{MutationID: "s3:1", MandateID: "human-import", SessionID: "s3", BaseRev: 5, Generation: 1, Command: Command{Kind: "cell.set", Sheet: "Sheet1", Cell: "Z9", Input: "1"}}
	_, err := s.Execute(t.Context(), k, late, a, e)
	if nested != nil {
		t.Fatalf("explicit prune: %v", nested)
	}
	var p *PreconditionError
	if !errors.As(err, &p) || !p.SnapshotRequired {
		t.Fatalf("stale edit across a pruned window: %v", err)
	}
}
