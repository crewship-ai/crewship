package api

import (
	"context"
	"database/sql"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// RecordAgentRunEnd stores the latest moment a run that starts now may last to,
// and drops the workspace's records that are more than a day over or whose run
// has ended. A run without a time limit never gets over by itself, and the
// queries that start at the oldest recorded run must not start at a finished one.
func RecordAgentRunEnd(ctx context.Context, db *sql.DB, workspace, agent, run string, ends time.Time) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO agent_run_ends(run_id,workspace_id,agent_id,ends_at) VALUES(?,?,?,?)
 ON CONFLICT(run_id) DO UPDATE SET ends_at=excluded.ends_at WHERE workspace_id=excluded.workspace_id AND agent_id=excluded.agent_id`,
		run, workspace, agent, tsformat.Format(ends)); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM agent_run_ends WHERE workspace_id=?1 AND (ends_at<?2 OR run_id<>?3 AND EXISTS(
  SELECT 1 FROM journal_entries e WHERE e.workspace_id=agent_run_ends.workspace_id AND e.trace_id=agent_run_ends.run_id
   AND e.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')))`, workspace, tsformat.Format(time.Now().Add(-24*time.Hour)), run)
	return err
}
