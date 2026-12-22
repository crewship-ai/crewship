package api

import (
	"context"
	"database/sql"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// RecordAgentRunEnd stores the latest moment a run that starts now may last to,
// and drops the workspace's records that are more than a day over.
func RecordAgentRunEnd(ctx context.Context, db *sql.DB, workspace, agent, run string, ends time.Time) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO agent_run_ends(run_id,workspace_id,agent_id,ends_at) VALUES(?,?,?,?)
 ON CONFLICT(run_id) DO UPDATE SET ends_at=excluded.ends_at WHERE workspace_id=excluded.workspace_id AND agent_id=excluded.agent_id`,
		run, workspace, agent, tsformat.Format(ends)); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM agent_run_ends WHERE workspace_id=? AND ends_at<?`, workspace, tsformat.Format(time.Now().Add(-24*time.Hour)))
	return err
}
