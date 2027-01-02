package backupplan

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// After a restore the scheduler neither catches up a plan that was switched
// off or deleted since the snapshot nor repeats a backup from it. A plan that
// did not change goes on.
func TestScheduler_RestoredSnapshotRunsOnlyUnchangedPlans(t *testing.T) {
	h := newHarness(t, "2026-09-30T01:00:00Z")
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	named := func(name string) *Plan { return h.plan(func(p *Plan) { p.Name = name }) }
	off, deleted, kept := named("off"), named("deleted"), named("kept")
	started := h.clock.Now()
	for _, phase := range []string{PhaseQueued, PhasePack} {
		run := &Run{Trigger: TriggerManual, Note: "old " + phase, Scope: ScopeWorkspaces, WorkspaceID: "ws_b", Status: StatusRunning,
			Phase: phase, Phases: initialPhases(false), NextAttemptAt: &started, Recipients: []string{h.key}, StartedAt: started}
		if _, err := insertRun(ctx, h.db, run); err != nil {
			t.Fatal(err)
		}
	}
	var path string
	if err := h.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
	exec(`VACUUM INTO '` + strings.ReplaceAll(snapshot, "'", "''") + `'`)
	exec(`UPDATE backup_plans SET enabled=0 WHERE id=?`, off.ID)
	exec(`DELETE FROM backup_plans WHERE id=?`, deleted.ID)
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.RestoreSnapshotReport(path, snapshot); err != nil {
		t.Fatal(err)
	}
	restored, err := database.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	h.db, h.svc.DB = restored.DB, restored.DB

	h.clock.Set(mustTime(t, "2026-10-05T12:00:00Z")) // every plan is overdue
	if n, err := h.svc.RecoverAtBoot(ctx); err != nil || n != 0 {
		t.Fatalf("recovered %d interrupted backups, %v; want none", n, err)
	}
	h.tick()
	h.tick()
	if n := len(h.exec.calls()); n != 1 {
		t.Fatalf("%d backups ran, want only the unchanged plan", n)
	}
	for _, plan := range []*Plan{off, deleted} {
		if runs := h.runs(plan.ID); len(runs) != 0 {
			t.Fatalf("plan %s ran: %+v", plan.Name, runs)
		}
	}
	if runs := h.runs(kept.ID); len(runs) != 1 || runs[0].Trigger != TriggerCatchup {
		t.Fatalf("unchanged plan: %+v", runs)
	}
}

// A backup that ran after the snapshot is not made again. The next one is.
func TestScheduler_RestoredSnapshotRepeatsNoBackup(t *testing.T) {
	h := newHarness(t, "2026-09-30T01:00:00Z")
	plan := h.plan(nil)
	var path string
	if err := h.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
	if _, err := h.db.Exec(`VACUUM INTO '` + strings.ReplaceAll(snapshot, "'", "''") + `'`); err != nil {
		t.Fatal(err)
	}
	h.clock.Set(mustTime(t, "2026-09-30T03:01:00Z"))
	h.tick()
	if n := len(h.exec.calls()); n != 1 {
		t.Fatalf("%d backups before the restore, want 1", n)
	}
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.RestoreSnapshotReport(path, snapshot); err != nil {
		t.Fatal(err)
	}
	restored, err := database.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	h.db, h.svc.DB = restored.DB, restored.DB
	h.tick()
	if runs := h.runs(plan.ID); len(runs) != 0 {
		t.Fatalf("the backup ran again: %+v", runs[0])
	}
	h.clock.Set(mustTime(t, "2026-10-01T03:01:00Z"))
	h.tick()
	h.tick()
	if runs := h.runs(plan.ID); len(runs) != 1 || len(h.exec.calls()) != 2 {
		t.Fatalf("%d backups the next day, want 1", len(runs))
	}
}
