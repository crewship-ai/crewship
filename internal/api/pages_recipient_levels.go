package api

import (
	"context"
	"slices"
)

// ListMembers exposes the workspace directory but only trusted administrators
// can see access modes. Other callers can check one directory entry at a time.
func (h *PageHandler) recipientOptions(ctx context.Context, q pageAuthQueryer, workspace string, page *pageRecord, selected string) (map[string][]string, error) {
	if selected == "" {
		allowed, err := callerReadsMemberAccess(ctx, q, workspace)
		if err != nil || !allowed {
			return nil, err
		}
	}
	return h.recipientLevels(ctx, q, workspace, page, selected, false)
}

// Only expose the levels that work on this item. Membership access policy
// remains private. A nil page denotes a folder.
func (h *PageHandler) recipientLevels(ctx context.Context, q pageAuthQueryer, workspace string, page *pageRecord, only string, includeProducer bool) (map[string][]string, error) {
	// loadPage omits the catalog's version fields. Read the actual pin
	// with the same reader as the grant so a stale catalog cannot authorize it.
	var shared bool
	if page != nil && !page.PrivateAudience && page.OwnerUserID != "" && page.OwnerCrewID == "" {
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_version_heads
 WHERE workspace_id=? AND page_id=? AND content_type='artifact_project' AND shared_version>0)`, workspace, page.ID).Scan(&shared); err != nil {
			return nil, err
		}
		shared = shared && h.artifactProjectEnabled(ctx)
	}
	// Membership in this workspace determines directory visibility. The
	// effective ceiling follows access.Store.HasRestrictedMembership.
	query := `SELECT wm.user_id, EXISTS(SELECT 1 FROM workspace_members other
 WHERE other.user_id=wm.user_id AND other.access_mode='restricted')
 FROM workspace_members wm JOIN users u ON u.id=wm.user_id
 WHERE wm.workspace_id=? AND u.suspended_at IS NULL`
	args := []any{workspace}
	if only != "" {
		query += " AND wm.user_id=?"
		args = append(args, only)
	}
	rows, err := q.QueryContext(ctx, query, args...)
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
		if includeProducer && page != nil && !guest && !page.PrivateAudience {
			levels[id] = append(levels[id], pageGrantProduce)
		}
	}
	return levels, rows.Err()
}

func (h *PageHandler) recipientCanReceive(ctx context.Context, q pageAuthQueryer, workspace string, page *pageRecord, user, level string) (bool, error) {
	levels, err := h.recipientLevels(ctx, q, workspace, page, user, level == pageGrantProduce)
	return slices.Contains(levels[user], level), err
}
