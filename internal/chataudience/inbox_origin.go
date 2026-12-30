package chataudience

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/crewship-ai/crewship/internal/inbox"
)

// inboxOrigin is what an item keeps of its run when retention deletes the run:
// whether it belonged to the workspace or, if not, the chat whose readers
// decide. It says where the text came from and not who may read it, which is
// asked anew for every reader. With neither, the start of the run was unknown
// and the text stays hidden from everybody.
type inboxOrigin struct {
	Run    string `json:"run"`
	Shared bool   `json:"shared,omitempty"`
	Chat   string `json:"chat,omitempty"`
}

// KeepInboxOrigins writes the origin of the given runs of a workspace into the
// items that repeat their text. It belongs into the transaction that deletes
// them, before the deletion. An origin is not looked at while its run exists,
// so it does no harm to a run that stays after all. runIDs is a JSON array.
func KeepInboxOrigins(ctx context.Context, tx *sql.Tx, workspaceID, runIDs string) error {
	rows, err := tx.QueryContext(ctx, `SELECT said.id, said.text_run, `+RoutineRunSharedSQL("said.text_run", "said.workspace_id")+`, COALESCE(`+routineRunChatSQL("said.text_run", "said.workspace_id")+`,'')
 FROM (SELECT item.id, item.workspace_id, gone.value AS text_run FROM json_each(?) gone CROSS JOIN inbox_items item
  ON item.workspace_id=? AND item.kind='message' AND item.source_id>gone.value||':' AND item.source_id<gone.value||';' AND `+inboxRunSQL+`=gone.value
 UNION ALL SELECT item.id, item.workspace_id, `+inboxRunSQL+` FROM inbox_items item
  WHERE item.workspace_id=? AND item.kind='run_needs_human' AND `+inboxRunSQL+` IN (SELECT value FROM json_each(?))) said`,
		runIDs, workspaceID, workspaceID, runIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := map[inboxOrigin][]string{}
	for rows.Next() {
		var id string
		var origin inboxOrigin
		if err := rows.Scan(&id, &origin.Run, &origin.Shared, &origin.Chat); err != nil {
			return err
		}
		if origin.Shared {
			origin.Chat = ""
		}
		items[origin] = append(items[origin], id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for origin, ids := range items {
		kept, err := json.Marshal(origin)
		if err != nil {
			return err
		}
		idsJSON, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_items SET payload_json=json_set(payload_json,'$.`+inbox.OriginKey+`',json(?)) WHERE id IN (SELECT value FROM json_each(?))`,
			string(kept), string(idsJSON)); err != nil {
			return err
		}
	}
	return nil
}

// keptOriginSQL is a field of the origin an item of alias keeps, once its run
// is gone. An origin that names another run than the text does not count.
func keptOriginSQL(alias, field string) string {
	payload := `CASE WHEN json_valid(` + alias + `.payload_json) THEN ` + alias + `.payload_json ELSE '{}' END`
	return `CASE WHEN json_extract(` + payload + `,'$.` + inbox.OriginKey + `.run')=` + alias + `.text_run
  AND NOT EXISTS (SELECT 1 FROM pipeline_runs kept WHERE kept.id=` + alias + `.text_run) THEN json_extract(` + payload + `,'$.` + inbox.OriginKey + `.` + field + `') END`
}

// inboxOriginKnownSQL is a hidden text whose origin can still be checked: the
// reader may not open it. Otherwise nobody can tell who may.
var inboxOriginKnownSQL = `(EXISTS (SELECT 1 FROM pipeline_runs known WHERE known.id=shown.text_run AND +known.workspace_id=shown.workspace_id)
  OR EXISTS (SELECT 1 FROM assignments known WHERE known.id=shown.text_run AND +known.workspace_id=shown.workspace_id)
  OR ` + keptOriginSQL("shown", "shared") + ` IS 1
  OR EXISTS (SELECT 1 FROM chats known WHERE known.id=` + keptOriginSQL("shown", "chat") + ` AND +known.workspace_id=shown.workspace_id))`
