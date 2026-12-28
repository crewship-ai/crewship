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

// memoryWithheldRun requires the same enabled revision the run received
// at dispatch. Disabling memory advances it even if no run makes a call
// before it is enabled again. Zero denotes a missing or withheld grant.
// Opening an artifact later through standing access only prevents writes
// (artifactScopedRun).
func memoryWithheldRun(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, agentID, runID string, revision int64) (bool, error) {
	var withheld bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_run_scope WHERE run_id=?1)
 OR EXISTS(SELECT 1 FROM artifact_unattended_runs WHERE run_id=?1)
 OR NOT EXISTS(SELECT 1 FROM agents WHERE id=?2 AND memory_enabled=1 AND memory_revision=?3 AND deleted_at IS NULL)`, runID, agentID, revision).Scan(&withheld)
	return withheld, err
}

// artifactLearningBlockedSQL asks about the chat of run ?1. It looks the runs of
// that chat up in idx_journal_run_started_chat, which is named because the
// planner otherwise reads every started run on the server; +c.id drops the
// affinity that would keep the index from being searched, and +entry_type has
// the run's own entry found by its trace instead of its type. json_valid is that
// index's own guard: a damaged entry is not in it. When the damaged entry is
// this run's own and nothing else names its chat, the answer is yes.
const artifactLearningBlockedSQL = `WITH chat(id) AS (
  SELECT chat_id FROM artifact_run_principals WHERE run_id=?1 AND chat_id<>''
  UNION SELECT json_extract(payload, '$.chat_id') FROM journal_entries
   WHERE trace_id=?1 AND +entry_type='run.started' AND json_valid(payload) AND json_extract(payload, '$.chat_id')<>'')
SELECT EXISTS(SELECT 1 FROM artifact_message_refs WHERE chat_id IN (SELECT id FROM chat))
 OR EXISTS(SELECT 1 FROM artifact_run_principals p JOIN artifact_run_access a ON a.run_id=p.run_id AND a.source='standing'
  WHERE p.chat_id IN (SELECT id FROM chat))
 OR EXISTS(SELECT 1 FROM chat c
  CROSS JOIN journal_entries j INDEXED BY idx_journal_run_started_chat
  CROSS JOIN artifact_unattended_runs u
  WHERE j.entry_type='run.started' AND json_valid(j.payload) AND json_extract(j.payload, '$.chat_id')=+c.id AND u.run_id=j.trace_id)
 OR NOT EXISTS(SELECT 1 FROM chat) AND EXISTS(SELECT 1 FROM journal_entries WHERE trace_id=?1 AND +entry_type='run.started' AND NOT json_valid(payload))`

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
	err := q.QueryRowContext(ctx, artifactLearningBlockedSQL, runID).Scan(&blocked)
	return blocked, err
}

// ArtifactLearningBlocked is artifactLearningBlocked for the host's prompt assembly.
func ArtifactLearningBlocked(ctx context.Context, db *sql.DB, runID string) (bool, error) {
	return artifactLearningBlocked(ctx, db, runID)
}
