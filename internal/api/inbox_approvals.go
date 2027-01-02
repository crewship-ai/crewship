package api

import (
	"context"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// inboxForReader projects the routine name from the payload the reader may
// see. List, detail and counts use the same name before filtering and paging.
// Bind the item arguments, the text reader and the workspace member in order.
func inboxForReader(items string) string {
	return `(SELECT inbox_items.*,
 CASE WHEN kind='message' AND ` + inboxPayloadText("subkind") + `='` + pipeline.NotSentSubkind + `'
 THEN COALESCE((SELECT p.name FROM pipelines p
 JOIN workspace_members m ON m.workspace_id=p.workspace_id AND m.user_id=reader.id AND m.access_mode='trusted'
 WHERE p.id=` + inboxPayloadText(pipeline.NotSentRoutine) + ` AND p.workspace_id=inbox_items.workspace_id AND p.deleted_at IS NULL),'')
 ELSE '' END AS routine_name
 FROM ` + chataudience.InboxForReader(items) + ` CROSS JOIN (SELECT ? AS id) reader) AS inbox_items`
}

func (item *inboxItemResponse) addRoutineName() {
	if item.Kind != inbox.KindMessage || item.Payload["subkind"] != pipeline.NotSentSubkind {
		return
	}
	delete(item.Payload, pipeline.NotSentRoutine)
	if item.RoutineName != "" {
		item.BodyMD = "Routine: " + escapeInlineMarkdown(strings.Join(strings.Fields(item.RoutineName), " ")) + "\n\n" + item.BodyMD
	}
}

func (h *InboxHandler) warnAboutApprovals(ctx context.Context, workspaceID string, rows []inboxItemResponse) {
	var tokens []string
	for _, row := range rows {
		if row.Kind == inbox.KindWaitpoint && row.State != "resolved" {
			tokens = append(tokens, row.SourceID)
		}
	}
	if len(tokens) == 0 {
		return
	}
	warnings, err := pipeline.ApprovalWarnings(ctx, h.db, workspaceID, tokens)
	if err != nil {
		h.logger.Warn("inbox approval warnings", "error", err)
	}
	for i := range rows {
		if rows[i].Kind != inbox.KindWaitpoint || rows[i].State == "resolved" {
			continue
		}
		if err != nil {
			rows[i].Warning = "It could not be checked whether this step will be carried out."
		} else {
			rows[i].Warning = warnings[rows[i].SourceID]
		}
	}
}
