package api

import (
	"context"
	"slices"
)

// Only expose the levels that work on this item. Membership access policy
// remains private. A nil page denotes a folder.
func (h *PageHandler) recipientLevels(ctx context.Context, q pageAuthQueryer, workspace string, page *pageRecord, only string) (map[string][]string, error) {
	shared := page != nil && !page.PrivateAudience && page.OwnerUserID != "" && page.OwnerCrewID == "" &&
		page.ArtifactContentType == "artifact_project" && page.ArtifactSharedVersion > 0 && h.artifactProjectEnabled(ctx)
	rows, err := q.QueryContext(ctx, `SELECT wm.user_id, EXISTS(
   SELECT 1 FROM workspace_members other WHERE other.user_id=wm.user_id AND other.access_mode='restricted')
   FROM workspace_members wm JOIN users u ON u.id=wm.user_id
   WHERE wm.workspace_id=? AND u.suspended_at IS NULL AND (?='' OR wm.user_id=?)`, workspace, only, only)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	levels := make(map[string][]string)
	for rows.Next() {
		var id string
		var guest bool
		if err := rows.Scan(&id, &guest); err != nil {
			return nil, err
		}
		switch {
		case guest:
			levels[id] = []string{}
			if shared && page.OwnerUserID != id {
				levels[id] = []string{pageGrantRead}
			}
		case page == nil:
			levels[id] = []string{pageGrantRead, pageGrantWrite}
		case page.PrivateAudience:
			levels[id] = []string{}
		case page.HasWorkbook:
			levels[id] = []string{pageGrantRead, pageGrantComment}
		default:
			levels[id] = []string{pageGrantRead, pageGrantComment, pageGrantWrite}
		}
		// Producer grants are separate from the human levels in the picker.
		if only != "" && page != nil && !guest && !page.PrivateAudience {
			levels[id] = append(levels[id], pageGrantProduce)
		}
	}
	return levels, rows.Err()
}

func (h *PageHandler) recipientCanReceive(ctx context.Context, q pageAuthQueryer, workspace string, page *pageRecord, user, level string) (bool, error) {
	levels, err := h.recipientLevels(ctx, q, workspace, page, user)
	return slices.Contains(levels[user], level), err
}
