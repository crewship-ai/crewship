package chataudience

import (
	"context"
	"database/sql"
	"encoding/json"
)

// ChatTextRun is a routine run that carries what was said in a chat, or may.
type ChatTextRun struct {
	// ChatID is empty when nothing proves which chat it was.
	ChatID string
	// PersonID asked for the run: in the chat, or by starting or repeating it.
	PersonID string
	// MaySend: that person may, right now, share the chat and act for the
	// workspace. Nobody else decides whether its text leaves the chat.
	MaySend bool
	// LacksRole: the person is a member whose role does not decide about it.
	LacksRole bool
}

// ChatTextOfRun returns nil for a run that belongs to the workspace. A run that
// is not there is an error: its text is nobody's to give away.
func ChatTextOfRun(ctx context.Context, db Queryer, workspaceID, runID string) (*ChatTextRun, error) {
	var shared bool
	var r ChatTextRun
	var starter, authority string
	err := db.QueryRowContext(ctx, `SELECT `+chatTextColumns()+`
 FROM pipeline_runs asked WHERE asked.id=? AND asked.workspace_id=?`, runID, workspaceID).Scan(&shared, &r.ChatID, &starter, &authority)
	if err != nil {
		return nil, err
	}
	if shared {
		return nil, nil
	}
	r.PersonID = chatStarter(workspaceID, r.ChatID, starter, authority)
	if r.ChatID == "" || r.PersonID == "" {
		return &r, nil
	}
	err = db.QueryRowContext(ctx, `SELECT `+SendDecideSQL("asked.id", "asked.workspace_id")+`,NOT EXISTS (SELECT 1 FROM workspace_members wm WHERE wm.workspace_id=asked.workspace_id AND wm.user_id=? AND wm.role IN ('OWNER','ADMIN','MANAGER'))
 FROM pipeline_runs asked WHERE asked.id=? AND asked.workspace_id=?`, append(SendDecideArgs(r.PersonID), r.PersonID, runID, workspaceID)...).Scan(&r.MaySend, &r.LacksRole)
	return &r, err
}

// SendDecideSQL is a run whose text from a chat the viewer decides about, and so
// may see on its cards: they asked for the run, may share the chat right now and
// act for the workspace. The same people may share a chat (chatshare), limited to
// those roles. Somebody who left and came back asks again. run and workspace are
// SQL expressions of the enclosing query, its arguments SendDecideArgs.
func SendDecideSQL(run, workspace string) string {
	return `EXISTS (SELECT 1 FROM pipeline_runs sent
 JOIN chats c ON c.id=` + routineRunChatSQL("sent.id", "sent.workspace_id") + ` AND +c.workspace_id=sent.workspace_id
 JOIN workspace_members wm ON wm.workspace_id=c.workspace_id AND wm.user_id=? AND wm.access_mode='trusted' AND wm.role IN ('OWNER','ADMIN','MANAGER')
 JOIN users u ON u.id=wm.user_id AND u.suspended_at IS NULL
 LEFT JOIN execution_origins o ON o.id=sent.chat_origin_id AND +o.workspace_id=sent.workspace_id
 WHERE sent.id=` + run + ` AND +sent.workspace_id=` + workspace + ` AND NOT ` + RoutineRunSharedSQL("sent.id", "sent.workspace_id") + `
 AND c.mode='CHAT' AND (c.origin IS NULL OR c.origin IN ('UI','CLI'))
 AND (c.created_by=wm.user_id OR (c.created_by IS NOT NULL AND wm.role IN ('OWNER','ADMIN')))
 AND CASE WHEN COALESCE(sent.invoking_agent_id,'')='' AND COALESCE(sent.invoking_user_id,'')<>'' THEN sent.invoking_user_id=wm.user_id
  WHEN json_valid(o.human_authority) THEN json_extract(o.human_authority,'$.user_id')=wm.user_id AND json_extract(o.human_authority,'$.member_id')=wm.id
   AND json_extract(o.human_authority,'$.workspace_id')=c.workspace_id AND json_extract(o.human_authority,'$.chat_id')=c.id
   AND json_extract(o.human_authority,'$.chat_generation')=c.authority_generation ELSE 0 END
 AND ` + VisibleSQL + `)`
}

func SendDecideArgs(userID string) []any { return append([]any{userID}, Args(userID)...) }

func chatTextColumns() string {
	return ` ` + RoutineRunSharedSQL("asked.id", "asked.workspace_id") + `,COALESCE(` + routineRunChatSQL("asked.id", "asked.workspace_id") + `,''),
 CASE WHEN COALESCE(asked.invoking_agent_id,'')='' THEN COALESCE(asked.invoking_user_id,'') ELSE '' END,
 COALESCE((SELECT o.human_authority FROM execution_origins o WHERE o.id=asked.chat_origin_id AND +o.workspace_id=asked.workspace_id),'')`
}

func chatStarter(workspaceID, chatID, starter, authority string) string {
	if starter != "" {
		return starter
	}
	var receipt Receipt
	if json.Unmarshal([]byte(authority), &receipt) != nil || receipt.ChatID != chatID || receipt.WorkspaceID != workspaceID || receipt.MemberID == "" || receipt.ChatGeneration == "" {
		return ""
	}
	return receipt.UserID
}

// ApprovalSource describes why an approval might have no effect.
type ApprovalSource struct{ Closed, Known, BlockedChat bool }

// ApprovalSources evaluates the same start and sharing rules for a page of
// cards. Each run's starter, not the person reading the page, decides sharing.
func ApprovalSources(ctx context.Context, db *sql.DB, workspaceID string, runs []string) (map[string]ApprovalSource, error) {
	ids, err := json.Marshal(runs)
	if err != nil {
		return nil, err
	}
	closed := startOfRunSQL(closedEventStartSQL, "asked.id", "asked.workspace_id")
	known := startOfRunSQL(`COALESCE(`+firedEventSQL("root", "id")+`,'')<>''`, "asked.id", "asked.workspace_id")
	rows, err := db.QueryContext(ctx, `SELECT asked.id,COALESCE(`+closed+`,1),COALESCE(`+known+`,0),`+chatTextColumns()+`
 FROM pipeline_runs asked WHERE asked.workspace_id=? AND asked.id IN (SELECT value FROM json_each(?))`, workspaceID, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sources := map[string]ApprovalSource{}
	people := map[string]string{}
	for rows.Next() {
		var id, chat, starter, authority string
		var shared bool
		var source ApprovalSource
		if err := rows.Scan(&id, &source.Closed, &source.Known, &shared, &chat, &starter, &authority); err != nil {
			return nil, err
		}
		source.BlockedChat = !source.Closed && !shared
		if source.BlockedChat && chat != "" {
			if person := chatStarter(workspaceID, chat, starter, authority); person != "" {
				people[id] = person
			}
		}
		sources[id] = source
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(people) == 0 {
		return sources, nil
	}
	viewers, err := json.Marshal(people)
	if err != nil {
		return nil, err
	}
	permitted, err := db.QueryContext(ctx, `SELECT viewer.run FROM (SELECT key AS run,value AS id FROM json_each(?)) viewer
 CROSS JOIN (SELECT ? AS ws) scope WHERE `+ofViewer(SendDecideSQL("viewer.run", "scope.ws")), string(viewers), workspaceID)
	if err != nil {
		return nil, err
	}
	defer permitted.Close()
	for permitted.Next() {
		var id string
		if err := permitted.Scan(&id); err != nil {
			return nil, err
		}
		sources[id] = ApprovalSource{}
	}
	return sources, permitted.Err()
}
