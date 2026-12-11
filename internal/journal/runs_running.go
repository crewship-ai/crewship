package journal

import (
	"context"
	"database/sql"
	"fmt"
)

// ListRunningAgentRuns returns the agent runs in flight in a workspace, newest
// first. It is the read behind the toolbar bell and the dashboard, which poll
// it from every open tab.
//
// The rows are the ones ListRuns returns for Status RUNNING with Kind agent.
// ListRuns finds them by aggregating every run the workspace ever had; this
// query picks the runs that may be open first and aggregates only those. There
// is no total and no offset: the callers show what runs now, not a page.
// limit counts runs, not entries, and is clamped like a ListRuns page.
func ListRunningAgentRuns(ctx context.Context, db *sql.DB, workspaceID string, limit int) ([]RunAggregated, error) {
	if workspaceID == "" {
		return nil, fmt.Errorf("journal: ListRunningAgentRuns requires workspace_id")
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > maxRunsPage {
		limit = maxRunsPage
	}
	query, args := runningAgentRunsSQL(workspaceID, limit)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("journal: list running agent runs: %w", err)
	}
	defer rows.Close()

	out := make([]RunAggregated, 0, maxRunsPage)
	for rows.Next() {
		r, err := scanRunAggregated(rows, workspaceID)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("journal: list running agent runs: %w", err)
	}
	return out, nil
}

// runningAgentRunsSQL builds the query of ListRunningAgentRuns.
//
// The candidate set may be too wide but never too narrow: the aggregate and the
// outer WHERE decide. That is why traces with a run.recovered_stop are added
// back. withoutRecoveredStop hides only the entries of the audited agent, so
// another agent's start on that trace can be open although a terminal exists.
//
// The starts must be found by entry type. UNION (which sorts both sides by
// trace_id) or a plain trace_id IS NOT NULL lets SQLite walk the trace index
// instead, and that holds every traced entry: hence UNION ALL and the unary +.
//
// A trace that also has pipeline.run.* entries is a routine run (the kind
// projection in runAggregateProjections), so it is left out. The two probes
// spell out COALESCE(trace_id, actor_id) so that each can use an index.
func runningAgentRunsSQL(workspaceID string, limit int) (string, []any) {
	cte, args := runAggregatesCTE(
		[]string{"started_at", "finished_at", "terminal_type", "agent_id", "mission_id",
			"triggered_by", "started_payload", "terminal_payload", "kind"},
		`workspace_id = ? AND entry_type LIKE 'run.%' AND trace_id IN (
        SELECT s.trace_id FROM journal_entries s
        WHERE s.workspace_id = ? AND s.entry_type = 'run.started' AND +s.trace_id IS NOT NULL
          AND NOT EXISTS (
              SELECT 1 FROM journal_entries t
              WHERE t.workspace_id = s.workspace_id AND t.trace_id = s.trace_id
                AND t.entry_type LIKE 'run.%'
                AND t.entry_type IN (`+sqlInPlaceholders(len(terminalEntryTypes))+`))
        UNION ALL
        SELECT a.trace_id FROM journal_entries a
        WHERE a.workspace_id = ? AND a.entry_type = 'run.recovered_stop' AND +a.trace_id IS NOT NULL)`)
	args = append(args, workspaceID, workspaceID)
	for _, t := range terminalEntryTypes {
		args = append(args, t)
	}
	args = append(args, workspaceID)

	query := cte + `
SELECT trace_id, started_at, finished_at, terminal_type,
       agent_id, mission_id, triggered_by, started_payload, terminal_payload, kind
FROM run_aggregates
WHERE started_at IS NOT NULL AND terminal_type IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM journal_entries p
      WHERE p.workspace_id = ? AND p.trace_id = run_aggregates.trace_id
        AND p.entry_type LIKE 'pipeline.run.%' AND ` + withoutRecoveredStop("p") + `)
  AND NOT EXISTS (
      SELECT 1 FROM journal_entries p
      WHERE p.workspace_id = ? AND p.trace_id IS NULL AND p.actor_id = run_aggregates.trace_id
        AND p.entry_type LIKE 'pipeline.run.%')
ORDER BY started_at DESC, trace_id
LIMIT ?`
	return query, append(args, workspaceID, workspaceID, limit)
}
