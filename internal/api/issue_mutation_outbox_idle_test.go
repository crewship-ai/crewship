package api

import (
	"context"
	"testing"
	"time"
)

// Every issue request drains the outbox after its own commit, and the worker
// drains every five seconds. With nothing due, a drain must not wait for the
// single writer: it used to open BEGIN IMMEDIATE for the empty claim and then
// run the receipt DELETE, so an idle drain stalled behind any other writer.
func TestIssueOutboxIdleDrainTakesNoWriter(t *testing.T) {
	h, _, ws, _, _, _ := newTestIssueHandler(t)
	ctx := t.Context()
	holder, err := h.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	// Leave one open connection idle for the drain, as a running server's pool
	// has. Opening a fresh SQLite connection is slow under -race (about 0.5 s on
	// a laptop) and would spend the deadline below without any writer wait.
	spare, err := h.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = spare.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err = spare.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = holder.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = holder.ExecContext(context.Background(), `ROLLBACK`) }()

	for _, workspace := range []string{ws, ""} {
		idle, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		err = h.drainIssueMutationOutbox(idle, 50, workspace)
		cancel()
		if err != nil {
			t.Fatalf("idle drain (workspace %q) waited for the writer: %v", workspace, err)
		}
	}
}

// Expired receipts are pruned in bounded batches until none are left; fresh
// receipts and failed ones stay.
func TestIssueOutboxReceiptPruneDrainsBacklogInBatches(t *testing.T) {
	h, _, ws, crew, lead, _ := newTestIssueHandler(t)
	mission := seedIssue(t, h.db, ws, crew, lead, "ENG-1", "BACKLOG")
	execOrFatal(t, h.db, `WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n < 1200)
INSERT INTO issue_mutation_outbox(id,workspace_id,mission_id,kind,payload,state,next_attempt_at,created_at,completed_at)
SELECT 'old' || n, ?, ?, 'journal', '{}', 'done', '2000-01-01T00:00:00.000Z', '2000-01-01T00:00:00.000Z', '2000-01-01T00:00:00.000Z' FROM c`, ws, mission)
	execOrFatal(t, h.db, `INSERT INTO issue_mutation_outbox(id,workspace_id,mission_id,kind,payload,state,next_attempt_at,created_at,completed_at,failed_at) VALUES
 ('fresh',?,?,'journal','{}','done','2000-01-01T00:00:00.000Z','2000-01-01T00:00:00.000Z',?,NULL),
 ('failed',?,?,'journal','{}','failed','2000-01-01T00:00:00.000Z','2000-01-01T00:00:00.000Z',NULL,'2000-01-01T00:00:00.000Z')`,
		ws, mission, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), ws, mission)
	if err := h.pruneIssueMutationReceipts(t.Context()); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM issue_mutation_outbox`).Scan(&left); err != nil || left != 2 {
		t.Fatalf("rows left after prune = %d (%v), want the fresh and the failed receipt", left, err)
	}
}
