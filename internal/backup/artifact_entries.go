package backup

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
)

// restoredEntries follows the data of Apps through a restore. The parts of an
// entry, its photos and the form of it that clients see, come only with the
// entry: one that is there already was decided about since the backup. In an
// App that is there already, an entry that comes back waits for the owner.
type restoredEntries struct {
	apps    map[string]bool // inserted by this restore
	entries map[[4]string]bool
	skipped []map[string]any
}

func artifactEntryKey(row map[string]any, id string) [4]string {
	return [4]string{rowString(row, "workspace_id"), rowString(row, "page_id"), rowString(row, "collection"), rowString(row, id)}
}

// prepare returns the row to insert, or nil for one that stays out.
func (e *restoredEntries) prepare(table string, row map[string]any, allowed map[string]bool) map[string]any {
	newApp := e.apps[rowString(row, "page_id")]
	switch table {
	case "artifact_data_documents":
		if newApp || !allowed["client_state"] || rowString(row, "client_state") == "hidden" {
			return row
		}
		row = maps.Clone(row)
		row["awaits_show"], row["client_state"], row["shown_at"], row["shown_by_user_id"] = 1, "pending", nil, nil
	case "artifact_entry_photos", "artifact_entry_approved", "artifact_entry_approved_photos":
		if !e.entries[artifactEntryKey(row, "document_id")] || !newApp && table != "artifact_entry_photos" {
			e.skipped = append(e.skipped, row)
			return nil
		}
	}
	return row
}

func (e *restoredEntries) inserted(table string, row map[string]any) {
	switch table {
	case "pages":
		e.apps[rowString(row, "id")] = true
	case "artifact_data_documents":
		e.entries[artifactEntryKey(row, "id")] = true
	}
}

// dropUnusedFiles gives up the restored files that only skipped parts name.
func (e *restoredEntries) dropUnusedFiles(ctx context.Context, tx *sql.Tx) error {
	for _, row := range e.skipped {
		for _, column := range []string{"sha256", "small_sha256"} {
			sha := rowString(row, column)
			if sha == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_file_blobs WHERE workspace_id=?1 AND page_id=?2 AND sha256=?3
				AND NOT EXISTS (SELECT 1 FROM artifact_file_uses WHERE workspace_id=?1 AND page_id=?2 AND sha256=?3)`, row["workspace_id"], row["page_id"], sha); err != nil {
				return fmt.Errorf("backup: drop unused entry file: %w", err)
			}
		}
	}
	return nil
}
