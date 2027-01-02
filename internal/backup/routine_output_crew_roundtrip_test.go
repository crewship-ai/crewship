package backup_test

import (
	"database/sql"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// The crew of a file output survives a restore, and in a fork it names the
// fork's crew. A dump from before the column restores with no crew.
func TestRoutineOutputCrewBackupRoundTrip(t *testing.T) {
	source := openMigratedDB(t)
	workspace := seedChatEntityHistory(t, source)
	var crew string
	if err := source.QueryRow(`SELECT id FROM crews WHERE workspace_id=? ORDER BY id LIMIT 1`, workspace).Scan(&crew); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('out-pl',?1,'out','Out','{}','h')`,
		`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at) VALUES('out-run',?1,'out-pl','out','completed','2026-12-01T00:00:00Z')`,
	} {
		if _, err := source.Exec(q, workspace); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := source.Exec(`INSERT INTO pipeline_step_executions(id,run_id,step_id,execution_path,attempt,kind,status,started_at) VALUES('out-ex','out-run','w','/w',1,'script','completed','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(`INSERT INTO pipeline_run_artifacts(id,run_id,step_execution_id,kind,label,state,source,created_at,crew_id) VALUES('out-file','out-run','out-ex','file','out.txt','available','/crew/shared/out.txt','2026-12-01T00:00:00Z',?)`, crew); err != nil {
		t.Fatal(err)
	}
	crewIn := func(db *sql.DB, ws string) (string, string) {
		t.Helper()
		var got sql.NullString
		var owner sql.NullString
		if err := db.QueryRow(`SELECT a.crew_id,c.workspace_id FROM pipeline_run_artifacts a JOIN pipeline_runs r ON r.id=a.run_id
			LEFT JOIN crews c ON c.id=a.crew_id WHERE r.workspace_id=? AND a.label='out.txt'`, ws).Scan(&got, &owner); err != nil {
			t.Fatal(err)
		}
		return got.String, owner.String
	}
	dump, err := backup.DumpWorkspace(t.Context(), source, workspace)
	if err != nil {
		t.Fatal(err)
	}
	target := openMigratedDB(t)
	if err := backup.RestoreDump(t.Context(), target, dump); err != nil {
		t.Fatal(err)
	}
	if got, _ := crewIn(target, workspace); got != crew {
		t.Fatalf("restored crew = %q, want %q", got, crew)
	}

	old, err := backup.DumpWorkspace(t.Context(), source, workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range old.Tables["pipeline_run_artifacts"] {
		delete(row, "crew_id")
	}
	oldTarget := openMigratedDB(t)
	if err := backup.RestoreDump(t.Context(), oldTarget, old); err != nil {
		t.Fatal(err)
	}
	if got, _ := crewIn(oldTarget, workspace); got != "" {
		t.Fatalf("a dump without the column restored crew %q", got)
	}

	if err := backup.RemapIDs(t.Context(), source, dump); err != nil {
		t.Fatal(err)
	}
	dump.Tables["workspaces"][0]["slug"] = "routine-output-fork"
	if err := backup.RestoreDump(t.Context(), source, dump); err != nil {
		t.Fatal(err)
	}
	fork, _ := dump.Tables["workspaces"][0]["id"].(string)
	if got, owner := crewIn(source, fork); got == "" || got == crew || owner != fork {
		t.Fatalf("fork output names crew %q of workspace %q, want a crew of %q", got, owner, fork)
	}
}
