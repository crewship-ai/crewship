package pipeline

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// seedExpiredRuns inserts n expired runs, run-0000 being the oldest.
func seedExpiredRuns(t *testing.T, db *sql.DB, pipelineID string, n int) {
	t.Helper()
	start := time.Now().Add(-200 * 24 * time.Hour)
	for i := range n {
		insertRunForRetention(t, db, fmt.Sprintf("%s-%04d", pipelineID, i), "ws_a", pipelineID, "completed",
			tsformat.Format(start.Add(time.Duration(i)*time.Minute)), "")
	}
}

func countRuns(t *testing.T, db *sql.DB, where string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSweepRunRetention_DeletesInBatchesAndResumes(t *testing.T) {
	db := openRetentionTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	seedExpiredRuns(t, db, "pln_a", 450)
	seedExpiredRuns(t, db, "pln_b", 5)
	// Stops the sweep partway: the newest run it may delete cannot be deleted yet.
	if _, err := db.Exec(`CREATE TRIGGER blocked BEFORE DELETE ON pipeline_runs WHEN OLD.id = 'pln_a-0439' BEGIN SELECT RAISE(ABORT, 'interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	emitter := retentionBoundaryEmitter{events: make(chan journal.Entry, 8)}

	first, err := SweepRunRetention(t.Context(), db, emitter, "ws_a", 90, 10)
	if err == nil {
		t.Fatal("interrupted sweep reported success")
	}
	if first == 0 || first >= 440 {
		t.Fatalf("interrupted sweep deleted %d of 440, want the batches before the failure", first)
	}
	if left := countRuns(t, db, `1=1`); left != 455-first {
		t.Errorf("%d runs left after reporting %d deleted of 455", left, first)
	}
	if _, err := db.Exec(`DROP TRIGGER blocked`); err != nil {
		t.Fatal(err)
	}
	second, err := SweepRunRetention(t.Context(), db, emitter, "ws_a", 90, 10)
	if err != nil || first+second != 440 {
		t.Fatalf("resumed sweep deleted %d after %d, %v; want 440 in all", second, first, err)
	}
	if n := countRuns(t, db, `pipeline_id = 'pln_a' AND id >= 'pln_a-0440'`); n != 10 || countRuns(t, db, `pipeline_id = 'pln_a'`) != 10 {
		t.Errorf("kept %d of the newest 10 runs", n)
	}
	if n := countRuns(t, db, `pipeline_id = 'pln_b'`); n != 5 {
		t.Errorf("pipeline under the keep floor has %d of 5 runs left", n)
	}
	for _, want := range []int{first, second} {
		if got := (<-emitter.events).Payload["deleted_count"]; got != want {
			t.Errorf("journal says %v deleted, want %d", got, want)
		}
	}
}

// The first batch's delete is followed by a change that protects a run of a
// later batch.
func TestSweepRunRetention_RechecksProtectionPerBatch(t *testing.T) {
	const target = "pln_a-0420"
	recent := tsformat.Format(time.Now())
	for name, change := range map[string]string{
		"resumed":          `UPDATE pipeline_runs SET status = 'running' WHERE id = '` + target + `'`,
		"pending approval": `INSERT INTO pipeline_waitpoints (token, workspace_id, pipeline_run_id) VALUES ('late', 'ws_a', '` + target + `')`,
		"replayed": `INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, status, started_at, replay_of)
			VALUES ('late', 'ws_a', 'pln_b', 'running', '` + recent + `', '` + target + `')`,
	} {
		t.Run(name, func(t *testing.T) {
			db := openRetentionTestDB(t)
			t.Cleanup(func() { _ = db.Close() })
			seedExpiredRuns(t, db, "pln_a", 450)
			if _, err := db.Exec(`CREATE TRIGGER late AFTER DELETE ON pipeline_runs WHEN OLD.id = 'pln_a-0000' BEGIN ` + change + `; END`); err != nil {
				t.Fatal(err)
			}
			n, err := SweepRunRetention(t.Context(), db, nil, "ws_a", 90, 10)
			if err != nil || n != 439 {
				t.Fatalf("deleted %d, %v; want 439", n, err)
			}
			if !runExists(t, db, target) {
				t.Error("deleted a run that became protected during the sweep")
			}
		})
	}
}
