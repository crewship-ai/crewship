package api

import (
	"context"
	"database/sql"
)

// artifactScopedRun reports whether this run works with artifacts: a human
// message bound it to attached ones (artifact_run_scope), it runs without a
// person and may reach them (artifact_unattended_runs), or it opened one through
// its agent's standing access (artifact_run_access, written when it is opened;
// a grant alone does not count). Such a run learns nothing from them: no memory
// write, no outcome verdict and no post-run consolidation, until the owner of
// that decision allows it. A lookup error is returned, never read as "not
// scoped".
func artifactScopedRun(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, runID string) (bool, error) {
	var scoped bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_run_scope WHERE run_id=?1)
 OR EXISTS(SELECT 1 FROM artifact_unattended_runs WHERE run_id=?1)
 OR EXISTS(SELECT 1 FROM artifact_run_access WHERE run_id=?1 AND source='standing')`, runID).Scan(&scoped)
	return scoped, err
}

// artifactLearningBlocked reports whether a run must feed no automatic
// learning (outcome verdict, post-run consolidation): it works with artifacts
// itself, or any run of the same chat did, whose transcript this run read. A
// memory write by the agent stays a matter of the run alone (artifactScopedRun).
// In a later message the agent is only told to save what a person asks for
// (orchestrator.savesMemoryOnRequest); the server cannot tell who decided.
func artifactLearningBlocked(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, runID string) (bool, error) {
	if scoped, err := artifactScopedRun(ctx, q, runID); err != nil || scoped {
		return scoped, err
	}
	var blocked bool
	err := q.QueryRowContext(ctx, `WITH chat(id) AS (
  SELECT chat_id FROM artifact_run_principals WHERE run_id=?1
  UNION SELECT json_extract(payload, '$.chat_id') FROM journal_entries WHERE trace_id=?1 AND entry_type='run.started')
SELECT EXISTS(SELECT 1 FROM artifact_message_refs WHERE chat_id IN (SELECT id FROM chat))
 OR EXISTS(SELECT 1 FROM artifact_run_principals p JOIN artifact_run_access a ON a.run_id=p.run_id AND a.source='standing'
  WHERE p.chat_id IN (SELECT id FROM chat))
 OR EXISTS(SELECT 1 FROM journal_entries j JOIN artifact_unattended_runs u ON u.run_id=j.trace_id
  WHERE j.entry_type='run.started' AND json_extract(j.payload, '$.chat_id') IN (SELECT id FROM chat WHERE id<>''))`, runID).Scan(&blocked)
	return blocked, err
}

// ArtifactLearningBlocked is artifactLearningBlocked for the host's prompt assembly.
func ArtifactLearningBlocked(ctx context.Context, db *sql.DB, runID string) (bool, error) {
	return artifactLearningBlocked(ctx, db, runID)
}
