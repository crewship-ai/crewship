package backup

import (
	"slices"
	"testing"
)

func TestRestoreReplayKeepsLocalMissionEditOnSecondImport(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, db, "edit")
	for _, id := range []string{"edited", "fresh"} {
		execAll(t, db, []any{`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,mission_type)
 VALUES(?,?,?,'a_cov_edit',?,?,'RESUMING','orchestration')`, id, ws, crew, id, id})
	}
	execAll(t, db, []any{`INSERT INTO mission_tasks(id,mission_id,assigned_agent_id,title) VALUES('task','edited','a_cov_edit','original')`})
	dump, err := DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatal(err)
	}
	const version = 20261211090100
	bundle := plaintextBundleFromDump(t, dump, withoutVersions(AppliedMigrationVersions(ctx, db), version))
	restore := func() {
		t.Helper()
		res, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: bundle, Actor: covAdminActor()})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.MigrationReplays, []int{version}) {
			t.Fatalf("unexpected replays %v", res.MigrationReplays)
		}
	}
	execAll(t, db, []any{`DELETE FROM mission_tasks WHERE id='task'`}, []any{`DELETE FROM missions WHERE id IN ('edited','fresh')`})
	restore()
	if countRows(t, db, `SELECT count(*) FROM missions WHERE id IN ('edited','fresh') AND status='FAILED'`) != 2 ||
		countRows(t, db, `SELECT count(*) FROM mission_tasks WHERE id='task' AND mission_id='edited' AND title='original'`) != 1 {
		t.Fatal("first restore did not repair both missions and restore the task")
	}
	// RESUMING deliberately matches the replay predicate. Reinsert the other
	// mission to exercise that predicate again in a non-empty partial restore.
	execAll(t, db,
		[]any{`UPDATE missions SET title='local title',description='local work',status='RESUMING',updated_at='2026-12-12T10:00:00Z' WHERE id='edited'`},
		[]any{`UPDATE mission_tasks SET title='local task' WHERE id='task'`},
		[]any{`INSERT INTO mission_tasks(id,mission_id,assigned_agent_id,title,task_order) VALUES('added','edited','a_cov_edit','new task',1)`},
		[]any{`DELETE FROM missions WHERE id='fresh'`})
	restore()
	if countRows(t, db, `SELECT count(*) FROM missions WHERE workspace_id=?`, ws) != 2 ||
		countRows(t, db, `SELECT count(*) FROM missions WHERE workspace_id=? AND crew_id=? AND lead_agent_id='a_cov_edit' AND
 ((id='edited' AND trace_id='edited' AND title='local title' AND description='local work' AND status='RESUMING' AND updated_at='2026-12-12T10:00:00Z')
 OR (id='fresh' AND trace_id='fresh' AND title='fresh' AND status='FAILED'))`, ws, crew) != 2 {
		t.Fatal("second restore changed local work or failed to repair the newly inserted mission")
	}
	if countRows(t, db, `SELECT count(*) FROM mission_tasks`) != 2 ||
		countRows(t, db, `SELECT count(*) FROM mission_tasks WHERE mission_id='edited' AND assigned_agent_id='a_cov_edit'
 AND ((id='task' AND title='local task') OR (id='added' AND title='new task'))`) != 2 {
		t.Fatal("second restore lost, duplicated or reassigned mission tasks")
	}
}

// A second restore can import fresh rows into a workspace that already holds
// both crews. Existing rows, including a matching composite key, keep their
// current values on each pass.
func TestRestoreReplayPreservesExistingCrewRows(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, db, "replay")
	const other = "crew_second"
	execAll(t, db,
		[]any{`INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,'Second','second')`, other, ws},
		[]any{`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a_second',?,?,'Second','second')`, ws, other},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('shared',?,'shared','fixture','u_cov_replay')`, ws},
	)
	mission := func(id, crewID, agentID string) {
		t.Helper()
		execAll(t, db, []any{`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,mission_type)
            VALUES(?,?,?,?,?,?,'RESUMING','orchestration')`, id, ws, crewID, agentID, id, id})
	}
	mission("imported", crew, "a_cov_replay")
	mission("collision", crew, "a_cov_replay")
	for _, crewID := range []string{crew, other} {
		execAll(t, db, []any{`INSERT INTO credential_crews(credential_id,crew_id) VALUES('shared',?)`, crewID})
	}
	dump, err := DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatal(err)
	}
	// Both links point at the same target-side credential. The restore has
	// no credential row to replace and reports any ignored link as a shortfall.
	delete(dump.Tables, "credentials")
	if len(dump.Tables["credential_crews"]) != 2 {
		t.Fatalf("fixture has %d credential links", len(dump.Tables["credential_crews"]))
	}
	versions := []int{20261211090100, 20261211100200}
	bundle := plaintextBundleFromDump(t, dump, withoutVersions(AppliedMigrationVersions(ctx, db), versions...))
	mission("local", other, "a_second")
	execAll(t, db,
		[]any{`UPDATE credentials SET deleted_at='2026-01-01' WHERE id='shared'`},
		[]any{`DELETE FROM credential_crews WHERE credential_id='shared' AND crew_id=?`, crew},
		[]any{`DELETE FROM missions WHERE id='imported'`},
	)
	for pass := 1; pass <= 2; pass++ {
		result, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: bundle, Actor: covAdminActor()})
		if err != nil {
			t.Fatalf("restore %d: %v", pass, err)
		}
		if !slices.Equal(result.MigrationReplays, versions) {
			t.Fatalf("restore %d replays %v", pass, result.MigrationReplays)
		}
		if got := countRows(t, db, `SELECT count(*) FROM missions WHERE (id IN ('collision','local') AND status='RESUMING') OR (id='imported' AND status='FAILED')`); got != 3 {
			t.Fatalf("restore %d: %d missions in expected state", pass, got)
		}
		if got := countRows(t, db, `SELECT count(*) FROM credential_crews WHERE credential_id='shared' AND crew_id=?`, other); got != 1 {
			t.Fatalf("restore %d: existing composite key lost", pass)
		}
		if got := countRows(t, db, `SELECT count(*) FROM credential_crews WHERE credential_id='shared' AND crew_id=?`, crew); got != 0 {
			t.Fatalf("restore %d: imported link not cleaned", pass)
		}
	}
}
