// Package triggerauthor records who set up what starts work by itself: a
// schedule, a webhook or an automation. The record grants nothing. A credential
// request of such a run may not be approved by these people.
package triggerauthor

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

const (
	AgentSchedule   = "agent_schedule"
	AgentWebhook    = "agent_webhook"
	RoutineSchedule = "routine_schedule"
	RoutineWebhook  = "routine_webhook"
	RoutineOnce     = "routine_once"
	Automation      = "automation"
)

type Execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Save records userID as the last person who saved the trigger. The first one
// recorded stays its founder. An empty userID means that an agent or the server
// saved it: nobody then vouches for what it runs now.
func Save(ctx context.Context, x Execer, kind, triggerID, workspaceID, userID string) error {
	_, err := x.ExecContext(ctx, `
INSERT INTO trigger_authors (kind, trigger_id, workspace_id, founder_user_id, editor_user_id, updated_at)
VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?)
ON CONFLICT(kind, trigger_id) DO UPDATE SET
    founder_user_id = COALESCE(trigger_authors.founder_user_id, excluded.founder_user_id),
    editor_user_id = excluded.editor_user_id, updated_at = excluded.updated_at`,
		kind, triggerID, workspaceID, userID, userID, tsformat.Format(time.Now()))
	if err != nil {
		return fmt.Errorf("record who saved %s: %w", kind, err)
	}
	return nil
}
