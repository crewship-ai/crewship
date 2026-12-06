package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

type crewHomeBackup struct {
	CreatedAt    time.Time `json:"created_at"`
	HomeCaptured bool      `json:"home_captured"`
}

// CrewHomeFolders returns read-only metadata about the crew home and the
// home section in the most recent catalogued backup of the crew.
func (h *ProxyHandler) CrewHomeFolders(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	crewID := r.PathValue("crewId")
	workspaceID := WorkspaceIDFromContext(ctx)
	if !canRole(RoleFromContext(ctx), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	found, err := crewExists(ctx, h.db, crewID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "crew exists check", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Crew not found")
		return
	}

	resp, err := h.ipcGet(ctx, fmt.Sprintf("/crews/%s/home-folders", url.PathEscape(crewID)))
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to fetch home folders")
		return
	}
	if resp.StatusCode != http.StatusOK {
		h.proxyJSON(w, resp)
		return
	}
	defer resp.Body.Close()
	var data struct {
		Folders json.RawMessage `json:"folders"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil || len(data.Folders) == 0 {
		replyError(w, http.StatusBadGateway, "Invalid home folder listing")
		return
	}

	backupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	latest, err := h.latestCrewHomeBackup(backupCtx, crewID, workspaceID)
	if err != nil {
		h.logger.Debug("crew home backup metadata unavailable", "crew_id", crewID, "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": data.Folders, "latest_backup": latest})
}

func (h *ProxyHandler) latestCrewHomeBackup(ctx context.Context, crewID, workspaceID string) (*crewHomeBackup, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT b.file_path
		FROM backup_catalog b JOIN crews c ON c.id = ? AND c.workspace_id = b.workspace_id
		WHERE b.workspace_id = ? AND (b.scope = 'workspace' OR (b.scope = 'crew' AND b.slug = c.slug))
		ORDER BY b.created_at DESC, b.id DESC
		LIMIT 20`, crewID, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return nil, err
		}
		manifest, err := backup.Inspect(ctx, file)
		if err != nil {
			return nil, err
		}
		if manifest.Contents.Workspace != nil && manifest.Contents.Workspace.ID != workspaceID {
			continue
		}
		for _, crew := range manifest.Contents.Crews {
			if crew.ID == crewID {
				return &crewHomeBackup{
					CreatedAt:    manifest.CreatedAt,
					HomeCaptured: slices.Contains(crew.VolumesIncluded, "home"),
				}, nil
			}
		}
	}
	return nil, rows.Err()
}
