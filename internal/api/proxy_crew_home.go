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
	FoldersPartial   bool              `json:"folders_partial"`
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
	if !requireCrewReach(w, r, h.db, crewID) {
		return
	}

	data := crewHomeFoldersResponse{Folders: []json.RawMessage{}, BackupStatus: "none"}
	if folders, partial, err := h.scanCrewHomeFolders(ctx, crewID); err != nil {
		h.logger.Debug("crew home folders unavailable", "crew_id", crewID, "error", err)
	} else {
		data.Folders = folders
		data.FoldersAvailable = true
		data.FoldersPartial = partial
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

func (h *ProxyHandler) scanCrewHomeFolders(ctx context.Context, crewID string) ([]json.RawMessage, bool, error) {
	scanCtx, cancel := context.WithTimeout(ctx, 11*time.Second)
	defer cancel()
	resp, err := h.ipcGet(scanCtx, fmt.Sprintf("/crews/%s/home-folders", url.PathEscape(crewID)))
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("home folder scan returned HTTP %d", resp.StatusCode)
	}
	var data struct {
		Folders []json.RawMessage `json:"folders"`
		Partial bool              `json:"partial"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, false, err
	}
	if data.Folders == nil {
		return nil, false, fmt.Errorf("invalid home folder listing")
	}
	return data.Folders, data.Partial, nil
}

func (h *ProxyHandler) latestCrewHomeBackup(ctx context.Context, crewID, workspaceID string) (*crewHomeBackup, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT file_path, created_at FROM backup_catalog
		WHERE workspace_id = ? AND scope IN ('workspace', 'crew')
		ORDER BY created_at DESC, id DESC`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Older catalog rows don't identify individual crews. Read manifests in
	// order and match stable IDs, including crews in workspace-scope backups.
	var unreadable error
	var latest *crewHomeBackup
	var matchedSecond string
	for rows.Next() {
		var file, catalogSecond string
		if err := rows.Scan(&file, &catalogSecond); err != nil {
			return nil, err
		}
		// Catalog timestamps have second precision. Compare manifest timestamps
		// within the matching second before skipping older catalog entries.
		if latest != nil && catalogSecond != matchedSecond {
			break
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
			if crew.ID == crewID && (latest == nil || manifest.CreatedAt.After(latest.CreatedAt)) {
				matchedSecond = catalogSecond
				latest = &crewHomeBackup{
					CreatedAt:    manifest.CreatedAt,
					HomeCaptured: slices.Contains(crew.VolumesIncluded, "home"),
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if latest != nil {
		return latest, nil
	}
	return nil, unreadable
}
