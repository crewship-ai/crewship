package chataudience

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
)

// What may go to readers nobody can check: an agent's recall and standup, a
// crew's memory, a card for every manager, a channel outside. They get only text
// that proves to belong to the whole workspace, by the same rule as for people
// (see sharedSourceSQL and workSharedSQL). An agent serves many people, so what
// it said in one person's chat must not surface in another's.

// ChatContentRecallSQL is a journal entry they may get. entry is the alias of
// journal_entries.
func ChatContentRecallSQL(entry string) string {
	return strings.ReplaceAll(`((NOT `+chatTextSQL+` AND NOT `+partTextSQL+`) OR `+openSourceSQL+`)`, "journal_entries.", entry+".")
}

// PeerConversationOpenSQL is the same for `peer_conversations`, named by alias.
func PeerConversationOpenSQL(alias string) string {
	return workSharedSQL(alias+".chat_id", "NULL", alias+".workspace_id")
}

// AssignmentOpenSQL is the same for `assignments`.
func AssignmentOpenSQL(alias string) string {
	return workSharedSQL(alias+".chat_id", "NULLIF("+alias+".chat_origin_id,'')", alias+".workspace_id")
}

// EscalationOpenSQL is the same for `escalations e`.
var EscalationOpenSQL = `(NOT (` + VerifiedTextSourceSQL + `) AND ` + workSharedSQL("e.chat_id", "NULL", "e.workspace_id") + `)`

// IsWorkspaceWide reports whether an entry may go to every member of the
// workspace at once with its text.
func (t JournalText) IsWorkspaceWide(ctx context.Context, db Queryer) (bool, error) {
	entry, text, err := t.IsOpen(ctx, db)
	return entry && text, err
}

// IsChatTextType is chatTextTypesSQL for callers holding an entry.
func IsChatTextType(entryType string) bool {
	return strings.Contains(chatTextTypesSQL, "'"+entryType+"'")
}

// IsRunErrorType is errorTypesSQL for callers holding an entry.
func IsRunErrorType(entryType string) bool {
	return strings.Contains(errorTypesSQL, "'"+entryType+"'")
}

// RoutineChatKey is the payload field that names the chat whose readers decide
// about the text of a routine entry. The host writes it, so the entry keeps its
// readers when its run has no row: a routine called by another one never has
// one, and retention deletes the others.
const RoutineChatKey = "routine_chat_id"

// RoutineRunIsPrivate answers for packages that cannot import this one whether
// the text of a run may not leave for readers nobody can check.
func RoutineRunIsPrivate(db Queryer) func(ctx context.Context, workspaceID, runID string) (bool, error) {
	return func(ctx context.Context, workspaceID, runID string) (bool, error) {
		shared, err := RoutineRunIsShared(ctx, db, workspaceID, runID)
		return !shared, err
	}
}

// RoutineRunChat reports whether a run belongs to the workspace and, when it
// does not, the chat whose readers decide about it. No chat means that nothing
// is known about the start.
func RoutineRunChat(ctx context.Context, db Queryer, workspaceID, runID string) (shared bool, chat string, err error) {
	err = db.QueryRowContext(ctx, `SELECT `+RoutineRunSharedSQL("asked.id", "asked.workspace_id")+`, COALESCE(`+routineRunChatSQL("asked.id", "asked.workspace_id")+`,'')
 FROM (SELECT ? AS id, ? AS workspace_id) asked`, runID, workspaceID).Scan(&shared, &chat)
	if shared || err != nil {
		chat = ""
	}
	return shared, chat, err
}

// StepChatSource is the same chat for the run behind the chat of a routine
// step. It is empty for every other chat.
func StepChatSource(ctx context.Context, db Queryer, workspaceID, chatID string) (string, error) {
	var run string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT step.pipeline_run_id FROM chats step WHERE step.id=? AND step.workspace_id=?),'')`,
		chatID, workspaceID).Scan(&run); err != nil || run == "" {
		return "", err
	}
	_, chat, err := RoutineRunChat(ctx, db, workspaceID, run)
	return chat, err
}

// OpenStepChats lists, by run, the chats of the steps of those runs that belong
// to the workspace. Retention asks before it deletes the runs, because nothing
// tells afterwards, and marks them (see openChatSQL).
func OpenStepChats(ctx context.Context, db *sql.DB, workspaceID string, runIDs []string) (map[string][]string, error) {
	ids, err := json.Marshal(runIDs)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT c.pipeline_run_id, c.id FROM chats c WHERE c.pipeline_run_id IN (SELECT value FROM json_each(?))
 AND c.workspace_id=? AND c.pipeline_step_id IS NOT NULL AND `+RoutineRunSharedSQL("c.pipeline_run_id", "c.workspace_id"), string(ids), workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := map[string][]string{}
	for rows.Next() {
		var run, id string
		if err := rows.Scan(&run, &id); err != nil {
			return nil, err
		}
		open[run] = append(open[run], id)
	}
	return open, rows.Err()
}
