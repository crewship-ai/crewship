package api

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// warnAboutApprovals adds what an open approval would not do.
func (h *InboxHandler) warnAboutApprovals(ctx context.Context, workspaceID string, rows []inboxItemResponse) {
	for i := range rows {
		if rows[i].Kind != inbox.KindWaitpoint || rows[i].State == "resolved" {
			continue
		}
		warning, err := pipeline.ApprovalWarning(ctx, h.db, workspaceID, rows[i].SourceID)
		if err != nil {
			h.logger.Warn("inbox approval warning", "error", err)
			warning = "It could not be checked whether this step will be carried out."
		}
		rows[i].Warning = warning
	}
}

// nameStoppedRoutines says in the message about a step that was not carried out
// which routine it was, to a member who may see routines. The stored message does
// not say it, and the reader does not get the id either.
func (h *InboxHandler) nameStoppedRoutines(ctx context.Context, workspaceID, reader string, rows []inboxItemResponse) {
	for i := range rows {
		if rows[i].Kind != inbox.KindMessage || rows[i].Payload["subkind"] != pipeline.NotSentSubkind {
			continue
		}
		routine, _ := rows[i].Payload[pipeline.NotSentRoutine].(string)
		delete(rows[i].Payload, pipeline.NotSentRoutine)
		var name string
		err := h.db.QueryRowContext(ctx, `SELECT p.name FROM pipelines p JOIN workspace_members m ON m.workspace_id=p.workspace_id AND m.user_id=? AND m.access_mode='trusted'
 WHERE p.id=? AND p.workspace_id=? AND p.deleted_at IS NULL`, reader, routine, workspaceID).Scan(&name)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				h.logger.Warn("inbox routine name", "error", err)
			}
			continue
		}
		rows[i].RoutineName = name
		rows[i].BodyMD = "Routine: " + escapeInlineMarkdown(strings.Join(strings.Fields(name), " ")) + "\n\n" + rows[i].BodyMD
	}
}
