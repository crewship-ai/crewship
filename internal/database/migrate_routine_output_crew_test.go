package database

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

const routineOutputCrewVersion = 20261222003000

// routineOutputCrewCases names each run and the crew its file output must get.
// "" means the record does not settle it.
var routineOutputCrewCases = map[string]string{
	"plain":         "crew_a", // one start
	"resumed":       "crew_a", // start and resume agree
	"moved":         "",       // the resume ran as another crew
	"resume_only":   "",       // the original start is gone
	"no_journal":    "",       // nothing recorded, although the routine names a crew
	"no_crew":       "",       // the start names none
	"foreign_crew":  "",       // the crew is in another workspace
	"other_actor":   "",       // not written by the server's own run loop
	"foreign_entry": "",       // the entry is in another workspace
}

func seedRoutineOutputCrew(t *testing.T, exec func(string, ...any)) {
	t.Helper()
	for _, ws := range []string{"ws_a", "ws_b"} {
		exec(`INSERT INTO workspaces(id,name,slug) VALUES(?,?,?)`, ws, ws, "slug-"+ws[3:])
	}
	for crew, ws := range map[string]string{"crew_a": "ws_a", "crew_a2": "ws_a", "crew_b": "ws_b"} {
		exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,?,?)`, crew, ws, crew, "slug-"+crew[5:])
	}
	exec(`INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,author_crew_id) VALUES('pl','ws_a','rt','rt','1.0','{}','h','crew_a')`)
	start := func(id, ws, actor, payload string) {
		exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,severity,actor_type,summary,payload)
			VALUES(?,?,'2026-12-01T00:00:00Z','pipeline.run.started','info',?,'started',?)`, id, ws, actor, payload)
	}
	for run := range routineOutputCrewCases {
		exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at) VALUES(?,'ws_a','pl','rt','completed','2026-12-01T00:00:00Z')`, run)
		exec(`INSERT INTO pipeline_step_executions(id,run_id,step_id,execution_path,attempt,kind,status,started_at) VALUES(?,?,'write','/write',1,'script','completed','2026-12-01T00:00:00Z')`, "ex_"+run, run)
		exec(`INSERT INTO pipeline_run_artifacts(id,run_id,step_execution_id,kind,label,state,source,created_at) VALUES(?,?,?,'file','f','available','/crew/shared/f','2026-12-01T00:00:00Z')`, "f_"+run, run, "ex_"+run)
	}
	payload := func(run, crew, extra string) string {
		return `{"run_id":"` + run + `","author_crew_id":"` + crew + `"` + extra + `}`
	}
	const resumed = `,"resumed":true`
	start("j1", "ws_a", "orchestrator", payload("plain", "crew_a", ""))
	start("j2", "ws_a", "orchestrator", payload("resumed", "crew_a", ""))
	start("j3", "ws_a", "orchestrator", payload("resumed", "crew_a", resumed))
	start("j4", "ws_a", "orchestrator", payload("moved", "crew_a", ""))
	start("j5", "ws_a", "orchestrator", payload("moved", "crew_a2", resumed))
	start("j6", "ws_a", "orchestrator", payload("resume_only", "crew_a", resumed))
	start("j7", "ws_a", "orchestrator", payload("no_crew", "", ""))
	start("j8", "ws_a", "orchestrator", payload("foreign_crew", "crew_b", ""))
	start("j9", "ws_a", "sidecar", payload("other_actor", "crew_a", ""))
	start("j10", "ws_b", "orchestrator", payload("foreign_entry", "crew_a", ""))

	// In "plain", a called routine wrote one file and the calling step another;
	// a step whose name only starts like the caller's is not inside it.
	exec(`INSERT INTO pipeline_step_executions(id,run_id,step_id,execution_path,attempt,kind,status,started_at) VALUES
		('call','plain','call','/call',1,'call_pipeline','completed','2026-12-01T00:00:00Z'),
		('nested','plain','write','/call/write',1,'script','completed','2026-12-01T00:00:00Z'),
		('sibling','plain','call-2','/call-2',1,'script','completed','2026-12-01T00:00:00Z')`)
	for _, id := range []string{"call", "nested", "sibling"} {
		exec(`INSERT INTO pipeline_run_artifacts(id,run_id,step_execution_id,kind,label,state,source,created_at) VALUES(?,'plain',?,'file','f','available','/crew/shared/f','2026-12-01T00:00:00Z')`, "f_"+id, id)
	}
	exec(`INSERT INTO pipeline_run_artifacts(id,run_id,step_execution_id,kind,label,state,source,created_at) VALUES('t_plain','plain','ex_plain','text','t','available','','2026-12-01T00:00:00Z')`)
}

func checkRoutineOutputCrew(t *testing.T, crewOf func(id string) string) {
	t.Helper()
	want := map[string]string{"f_call": "crew_a", "f_nested": "", "f_sibling": "crew_a", "t_plain": ""}
	for run, crew := range routineOutputCrewCases {
		want["f_"+run] = crew
	}
	for id, crew := range want {
		if got := crewOf(id); got != crew {
			t.Errorf("%s: crew %q, want %q", id, got, crew)
		}
	}
}

func TestMigrateRoutineOutputCrewFillsOnlyCertainRows(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "output-crew.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := ensureMigrationsTable(t.Context(), db.DB); err != nil {
		t.Fatal(err)
	}
	var baseline []migration
	for _, m := range migrations {
		if m.version < routineOutputCrewVersion {
			baseline = append(baseline, m)
		}
	}
	if err := applyRegistry(t.Context(), db.DB, baseline, silent); err != nil {
		t.Fatal(err)
	}
	seedRoutineOutputCrew(t, func(q string, args ...any) { execMigrationFixture(t, db, q, args...) })
	if err := Migrate(context.Background(), db.DB, silent); err != nil {
		t.Fatal(err)
	}
	crewOf := func(id string) string {
		var crew sql.NullString
		if err := db.QueryRow(`SELECT crew_id FROM pipeline_run_artifacts WHERE id=?`, id).Scan(&crew); err != nil {
			t.Fatal(err)
		}
		return crew.String
	}
	checkRoutineOutputCrew(t, crewOf)
	// Deleting the crew leaves the output, with an unknown crew.
	execMigrationFixture(t, db, `DELETE FROM crews WHERE id='crew_a'`)
	if got := crewOf("f_plain"); got != "" {
		t.Errorf("deleted crew still named: %q", got)
	}
}

// A bundle from before the column gets the same answer as an upgrade, in the
// restored workspace only.
func TestRestoreReplay_RoutineOutputCrewInRestoredWorkspaceOnly(t *testing.T) {
	f := newReplayFixture(t)
	seedRoutineOutputCrew(t, f.exec)
	crewOf := func(id string) string {
		var crew sql.NullString
		if err := f.conn.QueryRowContext(context.Background(), `SELECT crew_id FROM pipeline_run_artifacts WHERE id=?`, id).Scan(&crew); err != nil {
			t.Fatal(err)
		}
		return crew.String
	}
	f.replay(routineOutputCrewVersion, "ws_b")
	if n := f.count(`SELECT COUNT(*) FROM pipeline_run_artifacts WHERE crew_id IS NOT NULL`); n != 0 {
		t.Fatalf("the replay reached %d rows of a workspace that was not restored", n)
	}
	for range 2 {
		f.replay(routineOutputCrewVersion, "ws_a")
		checkRoutineOutputCrew(t, crewOf)
	}
}
