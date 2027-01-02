package pipeline

import (
	"context"
	"fmt"
)

// replaysWebhook reports whether the run replays, directly or through other
// replays, one that an inbound webhook started. A replay is recorded as the
// work of the person who started it, so the origin of its inputs is read from
// the runs it replays. When one of those is gone nothing shows who sent them,
// and the replay counts as one of a webhook run. A resumed run is asked by its own row, which is the only
// place that still names them.
func (e *Executor) replaysWebhook(ctx context.Context, in RunInput) (bool, error) {
	start := in.ReplayOf
	if start == "" && in.resume {
		start = in.RunIDOverride
	}
	if start == "" {
		return false, nil
	}
	var webhook bool
	// UNION, not UNION ALL: a run is visited once, whatever the rows say.
	err := e.store.db.QueryRowContext(ctx, `
WITH RECURSIVE replayed(id, triggered_via, replay_of) AS (
    SELECT id, triggered_via, replay_of FROM pipeline_runs WHERE id=? AND workspace_id=?
    UNION
    SELECT r.id, r.triggered_via, r.replay_of FROM pipeline_runs r JOIN replayed ON r.id=replayed.replay_of WHERE r.workspace_id=?
)
SELECT NOT EXISTS(SELECT 1 FROM replayed) OR EXISTS(SELECT 1 FROM replayed WHERE triggered_via=?
    OR (COALESCE(replay_of,'')<>'' AND NOT EXISTS (SELECT 1 FROM pipeline_runs source WHERE source.id=replayed.replay_of AND source.workspace_id=?)))`,
		start, in.WorkspaceID, in.WorkspaceID, string(TriggeredViaWebhook), in.WorkspaceID).Scan(&webhook)
	if err != nil {
		return false, fmt.Errorf("executor: origin of the replayed run: %w", err)
	}
	return webhook, nil
}
