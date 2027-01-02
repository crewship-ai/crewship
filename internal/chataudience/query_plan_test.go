package chataudience

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// A new installation has no table statistics, so the plan has to be right
// without them: the run behind a verdict is found by its trace, not by reading
// every run start of the workspace for each verdict.
func TestVerdictRunLookupUsesTheTraceIndex(t *testing.T) {
	db := testutil.MigratedDB(t)
	if _, err := db.Exec(`DROP TABLE IF EXISTS sqlite_stat1`); err != nil {
		// SQLite refuses to drop it; emptying it has the same effect.
		if _, err := db.Exec(`DELETE FROM sqlite_stat1`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`ANALYZE sqlite_schema`); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"journal":   {`SELECT COUNT(*) FROM journal_entries WHERE workspace_id='w' AND ` + DecisionJournalReadSQL, DecisionJournalReadArgs("u")},
		"run error": {`SELECT id FROM journal_entries WHERE workspace_id='w' AND ` + JournalTextWithheldSQL, JournalTextWithheldArgs("u")},
		"recall": {`SELECT e.id FROM journal_entries_fts JOIN journal_entries e ON e.rowid=journal_entries_fts.rowid
 WHERE journal_entries_fts MATCH 'word' AND e.workspace_id='w' AND ` + ChatContentRecallSQL("e"), nil},
	} {
		rows, err := db.Query(`EXPLAIN QUERY PLAN `+q.sql, q.args...)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(detail, " started") {
				continue
			}
			found++
			if !strings.Contains(detail, "trace_id=?") {
				t.Errorf("%s: %s", name, detail)
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if found == 0 {
			t.Errorf("%s: no lookup of the run in the plan", name)
		}
	}
}

// A list asks for the audience of every row, so each lookup behind it has to go
// by key; reading all runs once per row took minutes on a large installation.
func TestRunAudienceLooksUpRunsByKey(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statistics := range []string{"kept", "none"} {
		if statistics == "none" {
			for _, q := range []string{`DELETE FROM sqlite_stat1`, `ANALYZE sqlite_schema`} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
		}
		for name, q := range map[string]struct {
			sql  string
			args []any
		}{
			"runs":        {`SELECT listed.id FROM pipeline_runs listed WHERE listed.workspace_id='w' AND ` + RoutineRunReadSQL("listed.id", "listed.workspace_id"), RoutineRunReadArgs("u")},
			"shared runs": {`SELECT listed.id FROM pipeline_runs listed WHERE listed.workspace_id='w' AND ` + RoutineRunSharedSQL("listed.id", "listed.workspace_id"), nil},
			"one run":     {`SELECT ` + RoutineRunReadSQL("asked.id", "asked.workspace_id") + ` FROM (SELECT ? AS id, ? AS workspace_id) asked`, append(RoutineRunReadArgs("u"), "r", "w")},
			"approvals":   {`SELECT ` + RoutineRunReadSQL("wp.pipeline_run_id", "wp.workspace_id") + ` FROM pipeline_waitpoints wp WHERE wp.workspace_id='w'`, RoutineRunReadArgs("u")},
			"assignments": {`SELECT a.id FROM assignments a WHERE a.workspace_id='w' AND ` + AssignmentReadSQL("a"), HandedWorkReadArgs("u")},
			"journal":     {`SELECT id FROM journal_entries WHERE workspace_id='w' AND ` + DecisionJournalReadSQL, DecisionJournalReadArgs("u")},
			"run error":   {`SELECT id FROM journal_entries WHERE workspace_id='w' AND ` + JournalTextWithheldSQL, JournalTextWithheldArgs("u")},
		} {
			rows, err := db.Query(`EXPLAIN QUERY PLAN `+q.sql, q.args...)
			if err != nil {
				t.Fatal(err)
			}
			found := 0
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				_, table, _ := strings.Cut(detail, " ")
				table, _, _ = strings.Cut(table, " ")
				switch table {
				case "first", "next", "root", "own", "o", "work", "planned", "fired":
					found++
					if !strings.HasPrefix(detail, "SEARCH ") || !strings.Contains(detail, "(id=?)") {
						t.Errorf("%s, statistics %s: %s", name, statistics, detail)
					}
				}
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			if found == 0 {
				t.Errorf("%s: no lookup of a run in the plan", name)
			}
		}
	}
}
