package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
)

// pageContentStateQueries name what people and agents stored in a page. Each
// returns one text per row, built from version counters and ids, never from
// the content itself, so a large artifact costs no more than a small one.
//
// Left out on purpose, because they change without anybody saving anything:
// panel data that a producer keeps pushing, and generated previews, drawings
// and recalculated values. Edits still open in an editor are not stored yet.
var pageContentStateQueries = []struct{ name, query string }{
	{"spec", `SELECT json_array(max(seq),count(*)) FROM page_versions WHERE page_id=?`},
	{"project_draft", `SELECT json_array(revision,source_digest) FROM page_project_drafts WHERE page_id=?`},
	{"project_publications", `SELECT json_array(max(version),count(*)) FROM page_project_publications WHERE page_id=?`},
	// A version is immutable and holds its attached files. Word and Sheet save
	// here too; what is not shared yet is above shared_version.
	{"versions", `SELECT json_array(content_type,latest_version,shared_version) FROM artifact_version_heads WHERE page_id=?`},
	{"craft_proposals", `SELECT json_array(id,state) FROM craft_native_proposals WHERE page_id=? ORDER BY id`},
	{"design", `SELECT json_array(revision) FROM artifact_design_documents WHERE page_id=?`},
	{"document", `SELECT json_array(head_rev,content_generation) FROM documents WHERE page_id=?`},
	{"document_comments", `SELECT json_array(id,version,resolved) FROM document_comments WHERE page_id=? ORDER BY id`},
	{"workbook", `SELECT json_array(head_rev) FROM gridcraft_heads WHERE page_id=?`},
	{"mooring", `SELECT json_array(rev) FROM mooring_documents WHERE page_id=?`},
	{"slides", `SELECT json_array(head_rev,order_version) FROM slides_heads WHERE page_id=?`},
	{"comments", `SELECT json_array(id) FROM artifact_project_comments WHERE page_id=? ORDER BY id`},
	{"rows", `SELECT json_array(collection,id,version,awaits_show,client_state,shown_at) FROM artifact_data_documents WHERE page_id=? ORDER BY collection,id`},
	{"row_photos", `SELECT json_array(collection,document_id,position,sha256,alt) FROM artifact_entry_photos WHERE page_id=? ORDER BY collection,document_id,position`},
	{"row_proposals", `SELECT json_array(id,version) FROM artifact_entry_proposals WHERE page_id=? ORDER BY id`},
	{"client_answers", `SELECT json_array(id,revision) FROM artifact_client_answers WHERE page_id=? ORDER BY id`},
	{"client_messages", `SELECT json_array(id) FROM artifact_client_messages WHERE page_id=? ORDER BY id`},
}

// pageContentState is a digest of the stored content of a page. Two equal
// digests mean that nothing was saved, answered or removed in between.
func pageContentState(ctx context.Context, tx *sql.Tx, pageID string) (string, error) {
	sum := sha256.New()
	add := func(name, query string) error {
		rows, err := tx.QueryContext(ctx, query, pageID)
		if err != nil {
			return err
		}
		defer rows.Close()
		fmt.Fprintf(sum, "%s\n", name)
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				return err
			}
			fmt.Fprintf(sum, "%s\n", row)
		}
		return rows.Err()
	}
	for _, part := range pageContentStateQueries {
		if err := add(part.name, part.query); err != nil {
			return "", fmt.Errorf("content state, %s: %w", part.name, err)
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
