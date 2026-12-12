//go:build linux

package restrictedworkflow

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Completion re-checks every proof while it holds the writer. That re-check
// must stay on the open transaction: with one pooled connection, a read on
// another connection would wait for the writer's own connection.
func TestGraphCompletionRechecksProofsOnWriterTransaction(t *testing.T) {
	s, _ := fixture(t)
	receipt := admitFixtureJob(t, s)
	s.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if worked, err := s.DispatchNext(ctx); !worked || err != nil {
		t.Fatalf("dispatch with one connection: %v %v", worked, err)
	}
	var state string
	if err := s.db.QueryRowContext(t.Context(), `SELECT state FROM restricted_workflow_jobs WHERE id=?`, receipt.ID).Scan(&state); err != nil || state != "completed" {
		t.Fatalf("graph did not complete: %q %v", state, err)
	}
	j, err := s.load(t.Context(), receipt.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if out, err := s.readGraphOutputsIn(ctx, tx, j); err != nil || len(out) == 0 {
		t.Fatalf("valid proofs rejected under the writer: %#v %v", out, err)
	}
	// A revocation that lands before the writer is taken is still seen.
	if _, err = tx.ExecContext(ctx, `UPDATE access_attempts SET revoked_at='2026-09-30T13:00:00Z' WHERE id=?`, j.Origin); err != nil {
		t.Fatal(err)
	}
	if out, err := s.readGraphOutputsIn(ctx, tx, j); out != nil || !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked proof accepted under the writer: %#v %v", out, err)
	}
}
