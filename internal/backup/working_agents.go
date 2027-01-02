package backup

import (
	"context"
	"database/sql"
	"errors"
)

// WorkingAgents returns two SQL conditions on the agents table under the
// alias a. working: the agent has a work item that is starting or running,
// however long it takes; or its status says it is running and it has a run that
// started and has no end, and no work item, or one that waits to be reconciled
// because nobody has confirmed the end of that run: after a restart the agent
// may still work. stale: the status says so
// but neither exists, or that run is an hour past the agent's own limit. A
// status left behind by a crash must not put backups off for good.
//
// Older schemas without a journal have only the status to go by.
func WorkingAgents(ctx context.Context, db *sql.DB) (working, stale string, err error) {
	// The product writes upper case; rows of old versions may hold lower.
	const marked = `UPPER(a.status) IN ('RUNNING','BUSY')`
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_schema WHERE name = 'journal_entries' COLLATE NOCASE AND type IN ('table','view')`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return marked, `0`, nil
	}
	if err != nil {
		return "", "", err
	}
	limit := `1800`
	hasLimit, err := columnExists(ctx, db, "agents", "timeout_seconds")
	if err != nil {
		return "", "", err
	}
	if hasLimit {
		limit = `CASE WHEN a.timeout_seconds > 0 THEN a.timeout_seconds ELSE 1800 END`
	}
	// A run without a time limit has a recorded end that never passes while its
	// server runs; the next server bounds it, and moves it on while it finds the
	// agent at work, see boundUnlimitedSurvivors.
	recorded := ``
	hasEnds, err := columnExists(ctx, db, "agent_run_ends", "ends_at")
	if err != nil {
		return "", "", err
	}
	if hasEnds {
		recorded = ` OR EXISTS (SELECT 1 FROM agent_run_ends n WHERE n.run_id = started.trace_id AND n.workspace_id = started.workspace_id
			AND n.ends_at >= strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))`
	}
	item, itemRun := `0`, ``
	hasItems, err := columnExists(ctx, db, "work_items", "agent_id")
	if err != nil {
		return "", "", err
	}
	hasAttempts, err := columnExists(ctx, db, "work_attempts", "run_id")
	if err != nil {
		return "", "", err
	}
	if hasItems && hasAttempts {
		item = `EXISTS (SELECT 1 FROM work_items w WHERE w.agent_id = a.id AND w.state IN ('starting','running'))`
		unconfirmed := ``
		for _, column := range []struct{ name, open string }{{"run_status", `t.run_status = ''`}, {"runtime_end_confirmed_at", `t.runtime_end_confirmed_at IS NULL`}} {
			has, err := columnExists(ctx, db, "work_attempts", column.name)
			if err != nil {
				return "", "", err
			}
			if has {
				unconfirmed += ` AND ` + column.open
			}
		}
		itemRun = ` AND NOT EXISTS (SELECT 1 FROM work_attempts t WHERE t.run_id = started.trace_id
			AND NOT (EXISTS (SELECT 1 FROM work_items p WHERE p.id = t.work_id AND p.state = 'needs_reconciliation')` + unconfirmed + `))`
	}
	run := `EXISTS (SELECT 1 FROM journal_entries started
		WHERE started.agent_id = a.id AND started.entry_type = 'run.started' AND started.trace_id IS NOT NULL
		  AND (started.ts > strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-' || (3600 + ` + limit + `) || ' seconds')` + recorded + `)` + itemRun + `
		  AND NOT EXISTS (SELECT 1 FROM journal_entries ended
			WHERE ended.trace_id = started.trace_id AND ended.workspace_id = started.workspace_id
			  AND ended.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')
			  AND (ended.entry_type <> 'run.recovered_stop' OR ended.agent_id = started.agent_id)))`
	return `(` + item + ` OR ` + marked + ` AND ` + run + `)`, marked + ` AND NOT ` + item + ` AND NOT ` + run, nil
}
