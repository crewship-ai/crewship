package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
)

// What the rows of one card may weigh. Above either there is no preview.
const (
	appPreviewMaxRows      = 500
	appPreviewMaxDataBytes = 256 << 10
)

type appPreviewData struct {
	Collection string          `json:"collection"`
	Documents  []appPreviewRow `json:"documents"`
}

type appPreviewRow struct {
	ID        string                     `json:"id"`
	Version   int64                      `json:"version"`
	Value     map[string]json.RawMessage `json:"value"`
	UpdatedAt string                     `json:"updated_at"`
}

// appBlocksPreview leaves of an App made of blocks only its opening screen, the
// pictures of that screen and the fields it shows. The caller has decided which
// version its reader sees; the rows of an App are open to the same people.
// false is an App with no preview.
func (h *PageHandler) appBlocksPreview(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, page *artifacts.OpeningPage, body *appPreviewBody) (bool, error) {
	entry := page.Files[appkit.EntryPoint]
	source, ok := appkit.Opening(entry.Content)
	if !ok {
		return false, nil
	}
	entry.Content = source
	page.Files[appkit.EntryPoint] = entry

	attached := map[string]artifacts.AttachedFile{}
	for _, image := range page.Images {
		attached[image.Path] = image
	}
	page.Images = nil
	room := int64(artifacts.OpeningPageMaxImages)
	for _, file := range appkit.Files(source).Files {
		image, ok := attached[file.Path]
		// In the order of the screen: what does not fit is below the card's edge.
		if !ok || image.Size > room || len(page.Images) == artifacts.OpeningPageMaxFiles {
			continue
		}
		delete(attached, file.Path)
		room -= image.Size
		page.Images = append(page.Images, image)
	}

	fields := map[string][]string{}
	for name, use := range appkit.UseOf(source).Collections {
		fields[name] = append(fields[name], use.Fields...)
		for _, done := range use.Done {
			fields[done] = append(fields[done], "done")
		}
	}
	if len(fields) == 0 {
		return true, nil
	}
	if !h.artifactDataEnabled(ctx) {
		return false, nil
	}
	declared, err := artifacts.ParseDashboardCollections(page.Files["dashboard.json"].Content)
	if err != nil {
		return false, nil
	}
	rows, size := 0, 0
	slices.Sort(declared)
	for _, name := range declared {
		if fields[name] == nil {
			continue
		}
		data, n, err := readAppPreviewRows(ctx, tx, k, name, fields[name], appPreviewMaxRows-rows, appPreviewMaxDataBytes-size)
		if err != nil || data == nil {
			return false, err
		}
		rows, size = rows+len(data.Documents), size+n
		body.Data = append(body.Data, *data)
	}
	return true, nil
}

// readAppPreviewRows returns nil when the collection is larger than the limits.
func readAppPreviewRows(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, collection string, fields []string, maxRows, maxBytes int) (*appPreviewData, int, error) {
	const from = ` FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=?`
	var count, size int
	// The size first, so a large collection is never read into memory.
	if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(length(CAST(value_json AS BLOB))),0)`+from, k.WorkspaceID, k.PageID, collection).Scan(&count, &size); err != nil {
		return nil, 0, err
	}
	if count > maxRows || size > maxBytes {
		return nil, 0, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,version,value_json,updated_at`+from+` ORDER BY id`, k.WorkspaceID, k.PageID, collection)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := &appPreviewData{Collection: collection, Documents: []appPreviewRow{}}
	for rows.Next() {
		var row appPreviewRow
		var value string
		if err := rows.Scan(&row.ID, &row.Version, &value, &row.UpdatedAt); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal([]byte(value), &row.Value); err != nil {
			return nil, 0, err
		}
		for field := range row.Value {
			if !slices.Contains(fields, field) {
				delete(row.Value, field)
			}
		}
		out.Documents = append(out.Documents, row)
	}
	return out, size, rows.Err()
}
