package backup

import (
	"context"
	"database/sql"
	"fmt"
)

// addPageQuestionHolds puts into the dump the questions about a page that its
// execution origins came from. page_question_holds keeps only those whose
// message is deleted. The others are in craft_agent_message_documents, which
// stays out of the bundle: a restored message must not hand its document to an
// agent again. So they travel as holds, which only refuse writes.
//
// A bundle made before this carries neither, and nothing is guessed from it: a
// routine saved from a question then writes the page like any other.
func addPageQuestionHolds(ctx context.Context, tx *sql.Tx, workspaceID string, dump *DBDump) error {
	for _, table := range []string{"page_question_holds", "craft_agent_message_documents", "artifact_message_refs", "execution_origins"} {
		if exists, err := tableExists(ctx, tx, table); err != nil {
			return fmt.Errorf("backup: probe table %s: %w", table, err)
		} else if !exists {
			return nil
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT d.message_id, d.workspace_id, d.chat_id, d.page_id, d.source
 FROM execution_origins o
 JOIN craft_agent_message_documents d ON d.message_id=o.trigger_message_id AND d.workspace_id=o.workspace_id AND d.chat_id=o.chat_id
 WHERE o.workspace_id=? AND d.source='open_document'
  AND NOT EXISTS(SELECT 1 FROM artifact_message_refs r WHERE r.message_id=d.message_id AND r.workspace_id=d.workspace_id AND r.page_id=d.page_id)
  AND NOT EXISTS(SELECT 1 FROM page_question_holds h WHERE h.message_id=d.message_id AND h.workspace_id=d.workspace_id)
 ORDER BY d.message_id`, workspaceID)
	if err != nil {
		return fmt.Errorf("backup: select questions about pages: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var message, workspace, chat, page, source string
		if err := rows.Scan(&message, &workspace, &chat, &page, &source); err != nil {
			return fmt.Errorf("backup: scan questions about pages: %w", err)
		}
		dump.Tables["page_question_holds"] = append(dump.Tables["page_question_holds"], map[string]any{
			"message_id": message, "workspace_id": workspace, "chat_id": chat, "page_id": page, "source": source,
		})
	}
	return rows.Err()
}
