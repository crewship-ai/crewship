package chataudience

import (
	"context"
	"encoding/json"
)

// A run that carries what was said in somebody's chat, or that nothing is known
// about, is open to a role. Reading it that way is recorded like reading the chat:
// who, which run and when, never what it says. Record once the answer is complete
// and before it leaves: a repeated read adds nothing for an hour, so a record of
// something that was never handed out would hide the real one.

// RecordRunReads records those of the runs, all of them readable for the person,
// that only their role opens. A run they started, one of the workspace and one
// from their own chat leave no record.
func RecordRunReads(ctx context.Context, db recorder, workspaceID, userID string, runIDs []string) error {
	return recordForeign(ctx, db, workspaceID, userID, "allowed", SurfaceRun, "routine_run", runIDs,
		`pipeline_runs`, RoutineRunReadSQL("seen.id", "seen.workspace_id"), RoutineRunReadArgs(userID))
}

// RecordRunReplay records that a person asks to repeat a run that only their role
// opens. Call it before the start and start nothing when it fails: afterwards the
// answer could neither be given nor the work undone.
func RecordRunReplay(ctx context.Context, db recorder, workspaceID, userID, runID string) error {
	return recordForeign(ctx, db, workspaceID, userID, "requested", SurfaceRunReplay, "routine_run", []string{runID},
		`pipeline_runs`, RoutineRunReadSQL("seen.id", "seen.workspace_id"), RoutineRunReadArgs(userID))
}

// RecordPendingRunReads is RecordRunReads for starts that still wait in the queue, whose
// inputs are what the run will work with.
func RecordPendingRunReads(ctx context.Context, db recorder, workspaceID, userID string, pendingIDs []string) error {
	return recordForeign(ctx, db, workspaceID, userID, "allowed", SurfaceRun, "queued_run", pendingIDs,
		`pending_runs`, PendingRunReadSQL("seen"), PendingRunReadArgs(userID))
}

// recordForeign records the ids that the rule opens to the person and that it would
// not open without their role. An entry can name a run the person only knows to
// exist; there is nothing to record about that.
func recordForeign(ctx context.Context, db recorder, workspaceID, userID, result string, surface Surface, kind string, ids []string, table, rule string, args []any) error {
	if len(ids) == 0 {
		return nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT seen.id FROM json_each(?) wanted CROSS JOIN `+table+` seen ON seen.id=wanted.value WHERE seen.workspace_id=? AND `+rule+` AND NOT `+personally(rule),
		append(append([]any{string(raw), workspaceID}, args...), args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var foreign []overseen
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		foreign = append(foreign, overseen{kind, id})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	if surface == SurfaceRunReplay {
		return recordEach(ctx, db, RunOversightAction, workspaceID, userID, result, surface, foreign)
	}
	return recordReads(ctx, db, RunOversightAction, workspaceID, userID, result, surface, foreign)
}
