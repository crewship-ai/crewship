package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
)

// An App whose entry point is app.json is drawn by Crewship from blocks. Every
// save goes through artifactProjectRequest, so a person, an agent and the CLI
// get the same check. Restoring a version does not repeat it: a saved version
// can always be brought back. Sharing does, because readers see the result.

func checkAppKitSource(entryPoint string, files map[string]artifacts.VersionFile) error {
	if _, ok := files[entryPoint]; !ok || entryPoint != appkit.EntryPoint {
		return nil
	}
	return appkit.CheckFiles(files).Err()
}

// appKitWarnings explains what is still missing in the App that was just
// saved. Files are attached after the sources, so a missing one cannot stop
// the save. A failed look-up only loses the warnings about files.
func (h *PageHandler) appKitWarnings(ctx context.Context, k artifacts.VersionKey, version int64, req artifacts.VersionRequest) []appkit.Problem {
	if req.EntryPoint != appkit.EntryPoint {
		return nil
	}
	result := appkit.CheckFiles(req.Files)
	attached, err := attachedFileTypes(ctx, h.db, k, version)
	if err != nil {
		h.logger.Warn("read attached files for app warnings", "page_id", k.PageID, "error", err)
		return result.Warnings
	}
	warnings := append(result.Warnings, result.MissingWarnings(attachedIn(attached))...)
	return append(warnings, result.TypeWarnings(func(path string) string { return attached[path] })...)
}

type appKitMissingFilesError struct{ paths []string }

func (e *appKitMissingFilesError) Error() string {
	return "This version shows files that are not attached to it: " + strings.Join(e.paths, ", ") + ". Attach them, then share the new version."
}

// checkAppKitShare refuses to share an App that readers could not open or that
// would show them empty places. It repeats the whole check of a save, since a
// version can be older than the check or come from a restore. It runs in the
// transaction that moves the shared version; a version that does not exist, or
// a request made on an older state, is left to that transaction. A picture that
// is none only warns: readers see its description.
func checkAppKitShare(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, base, version int64) ([]appkit.Problem, error) {
	var current bool
	err := tx.QueryRowContext(ctx, `SELECT (SELECT max(n.version) FROM artifact_versions n WHERE n.workspace_id=v.workspace_id AND n.page_id=v.page_id)=? FROM artifact_versions v WHERE v.workspace_id=? AND v.page_id=? AND v.version=? AND json_extract(v.manifest_json,'$.entry_point')=?`, base, k.WorkspaceID, k.PageID, version, appkit.EntryPoint).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !current {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	manifest, err := artifacts.ReadVersionTx(ctx, tx, k, version)
	if err != nil {
		return nil, err
	}
	result := appkit.CheckFiles(manifest.Files)
	if err = result.Err(); err != nil {
		return nil, err
	}
	attached, err := attachedFileTypes(ctx, tx, k, version)
	if err != nil {
		return nil, err
	}
	missing := result.Missing(attachedIn(attached))
	if len(missing) == 0 {
		return result.TypeWarnings(func(path string) string { return attached[path] }), nil
	}
	refusal := &appKitMissingFilesError{}
	for _, file := range missing {
		refusal.paths = append(refusal.paths, file.Path)
	}
	return nil, refusal
}

// attachedFileTypes maps the path of each attached file to the type the server
// stored with it.
func attachedFileTypes(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, k artifacts.VersionKey, version int64) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT path,media_type FROM artifact_version_files WHERE workspace_id=? AND page_id=? AND version=?`, k.WorkspaceID, k.PageID, version)
	if err != nil {
		return nil, fmt.Errorf("read attached files: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var path, mediaType string
		if err = rows.Scan(&path, &mediaType); err != nil {
			return nil, err
		}
		out[path] = mediaType
	}
	return out, rows.Err()
}

func attachedIn(types map[string]string) func(path string) bool {
	return func(path string) bool { _, ok := types[path]; return ok }
}

type appKitErrorResponse struct {
	Error    string           `json:"error"`
	Code     string           `json:"code"`
	Problems []appkit.Problem `json:"problems,omitempty"`
	Missing  []string         `json:"missing,omitempty"`
}

func appKitRefusal(w http.ResponseWriter, err error) bool {
	var invalid *appkit.Error
	if errors.As(err, &invalid) {
		writeJSON(w, http.StatusBadRequest, appKitErrorResponse{Error: invalid.Error(), Code: "app_invalid", Problems: invalid.Problems})
		return true
	}
	var missing *appKitMissingFilesError
	if errors.As(err, &missing) {
		writeJSON(w, http.StatusConflict, appKitErrorResponse{Error: missing.Error(), Code: "app_files_missing", Missing: missing.paths})
		return true
	}
	return false
}
