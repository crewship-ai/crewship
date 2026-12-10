package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Interrupting a run, and the status updates on the way there, store ended_at
// and updated_at in the fixed-width tsformat every other pipeline_runs writer
// and reader uses. The space form datetime('now','subsec') wrote failed to
// parse, so an interrupted run read back with a zero end time, and it sorted
// before any tsformat value of the same day.
func TestRunStore_InterruptAndUpdatesWriteTsformat(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	before := time.Now().Add(-time.Second)
	for _, id := range []string{"run_mark", "run_boot"} {
		if err := store.Insert(ctx, &RunRecord{ID: id, WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "s", Status: RunStatusQueued}); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkRunning(ctx, id, "step"); err != nil {
			t.Fatal(err)
		}
	}
	var updated string
	if err := db.QueryRow(`SELECT updated_at FROM pipeline_runs WHERE id = 'run_mark'`).Scan(&updated); err != nil {
		t.Fatal(err)
	}
	if !isTsformat(updated) {
		t.Fatalf("MarkRunning updated_at = %q, want tsformat", updated)
	}
	if err := store.MarkInterrupted(ctx, "run_mark", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverInterruptedAtBoot(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"run_mark", "run_boot"} {
		var ended, updated string
		if err := db.QueryRow(`SELECT ended_at, updated_at FROM pipeline_runs WHERE id = ?`, id).Scan(&ended, &updated); err != nil {
			t.Fatal(err)
		}
		if !isTsformat(ended) || !isTsformat(updated) {
			t.Fatalf("%s: ended_at = %q, updated_at = %q, want tsformat", id, ended, updated)
		}
		rec, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Status != RunStatusInterrupted || rec.EndedAt == nil || rec.EndedAt.Before(before) || rec.UpdatedAt.Before(before) {
			t.Fatalf("%s read back as status %s, ended %v, updated %v", id, rec.Status, rec.EndedAt, rec.UpdatedAt)
		}
	}
}

// A row an older binary wrote in the space form, before the backfill reached
// it, still reads back with its real time.
func TestParseRFC3339Opt_ReadsTheSQLiteSpaceForm(t *testing.T) {
	got, err := parseRFC3339Opt("2026-12-10 08:00:00.123")
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 10, 8, 0, 0, 123e6, time.UTC); !got.Equal(want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
}

func isTsformat(s string) bool {
	t, err := time.Parse(time.RFC3339Nano, s)
	return err == nil && tsformat.Format(t) == s
}
