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

type crewHomeFoldersResponse struct {
	Folders          []json.RawMessage `json:"folders"`
	FoldersAvailable bool              `json:"folders_available"`
	LatestBackup     *crewHomeBackup   `json:"latest_backup"`
	BackupStatus     string            `json:"backup_status"`
}

// CrewHomeFolders reports the live directory scan and the latest readable
// catalogued backup independently.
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

	data := crewHomeFoldersResponse{Folders: []json.RawMessage{}, BackupStatus: "none"}
	if folders, err := h.scanCrewHomeFolders(ctx, crewID); err != nil {
		h.logger.Debug("crew home folders unavailable", "crew_id", crewID, "error", err)
	} else {
		data.Folders = folders
		data.FoldersAvailable = true
	}

	backupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	data.LatestBackup, err = h.latestCrewHomeBackup(backupCtx, crewID, workspaceID)
	if err != nil {
		h.logger.Debug("crew home backup metadata unavailable", "crew_id", crewID, "error", err)
		data.BackupStatus = "unavailable"
	} else if data.LatestBackup != nil {
		data.BackupStatus = "available"
	}
	writeJSON(w, http.StatusOK, data)
}

func (h *ProxyHandler) scanCrewHomeFolders(ctx context.Context, crewID string) ([]json.RawMessage, error) {
	scanCtx, cancel := context.WithTimeout(ctx, 11*time.Second)
	defer cancel()
	resp, err := h.ipcGet(scanCtx, fmt.Sprintf("/crews/%s/home-folders", url.PathEscape(crewID)))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("home folder scan returned HTTP %d", resp.StatusCode)
	}
	var data struct {
		Folders []json.RawMessage `json:"folders"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	if data.Folders == nil {
		return nil, fmt.Errorf("invalid home folder listing")
	}
	return data.Folders, nil
}

func (h *ProxyHandler) latestCrewHomeBackup(ctx context.Context, crewID, workspaceID string) (*crewHomeBackup, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT file_path FROM backup_catalog
		WHERE workspace_id = ? AND scope IN ('workspace', 'crew')
		ORDER BY created_at DESC, id DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Older catalog rows don't identify individual crews. Read manifests in
	// order and match stable IDs, including crews in workspace-scope backups.
	var unreadable error
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return nil, err
		}
		manifest, err := backup.Inspect(ctx, file)
		if err != nil {
			if unreadable == nil {
				unreadable = err
			}
			continue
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, unreadable
}
