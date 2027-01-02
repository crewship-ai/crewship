package chataudience

// Work one agent handed to another, what they asked each other and what they
// asked a person repeat the chat they come from. They are read with that chat.
// What proves to belong to the workspace (workSharedSQL) is open to every member.
// A source that is missing, gone or was never written down is not.

// handedWorkReadSQL is a row that names a chat and, where the table keeps one,
// the execution origin of a person's chat further up. All are SQL expressions of
// the enclosing query. The arguments are chatTextReadArgs.
func handedWorkReadSQL(chat, origin, workspace string) string {
	step := `(SELECT step.pipeline_run_id FROM chats step WHERE step.id=` + chat + ` AND +step.workspace_id=` + workspace + `)`
	mission := `(SELECT up.chat_origin_id FROM missions up WHERE up.id=` + chat + ` AND +up.workspace_id=` + workspace + `)`
	source := `COALESCE(` + origin + `,` + mission + `)`
	person := `CASE WHEN ` + step + ` IS NOT NULL THEN ` + routineRunChatSQL(step, workspace) + ` ELSE COALESCE((SELECT NULLIF(o.chat_id,'') FROM execution_origins o WHERE o.id=` + source + ` AND +o.workspace_id=` + workspace + `),` + chat + `) END`
	return `(` + chatTextReadSQL(workspace, person, person+","+chat) + `
 OR ` + workSharedSQL(chat, origin, workspace) + `)`
}

// AssignmentReadSQL is what a person may read of `assignments`, named by alias.
// Its arguments are HandedWorkReadArgs.
func AssignmentReadSQL(alias string) string {
	return handedWorkReadSQL(alias+".chat_id", "NULLIF("+alias+".chat_origin_id,'')", alias+".workspace_id")
}

// PeerConversationReadSQL is the same for `peer_conversations`.
func PeerConversationReadSQL(alias string) string {
	return handedWorkReadSQL(alias+".chat_id", "NULL", alias+".workspace_id")
}

func HandedWorkReadArgs(userID string) []any { return chatTextReadArgs(userID) }

// EscalationReadSQL is what a person may read of `escalations e`. The rule for a
// question whose source run was verified applies as well.
var EscalationReadSQL = `(NOT (` + VerifiedTextSourceSQL + `) OR (` + VerifiedTextReadSQL + `)) AND ` + handedWorkReadSQL("e.chat_id", "NULL", "e.workspace_id")

func EscalationReadArgs(userID string) []any {
	return append(VerifiedTextReadArgs(userID), HandedWorkReadArgs(userID)...)
}

// MissionReadSQL is what a person may read of `missions`, named by alias: its
// title, its brief and what its tasks came to. Its arguments are
// HandedWorkReadArgs.
func MissionReadSQL(alias string) string {
	return handedWorkReadSQL(alias+".id", "NULL", alias+".workspace_id")
}

// MissionTaskReadSQL is what a person may read of `mission_tasks mt` joined to
// its `missions m`: the audience of the assignment that did the task, or of the
// mission when it never had one. An assignment that is gone proves nothing. Its
// arguments are MissionTaskReadArgs.
var MissionTaskReadSQL = `CASE WHEN EXISTS (SELECT 1 FROM assignments a WHERE a.id=mt.assignment_id AND a.workspace_id=m.workspace_id)
 THEN EXISTS (SELECT 1 FROM assignments a WHERE a.id=mt.assignment_id AND a.workspace_id=m.workspace_id AND ` + AssignmentReadSQL("a") + `)
 ELSE ` + handedWorkReadSQL("CASE WHEN COALESCE(mt.assignment_id,'')='' THEN m.id END", "NULL", "m.workspace_id") + ` END`

func MissionTaskReadArgs(userID string) []any {
	return append(HandedWorkReadArgs(userID), HandedWorkReadArgs(userID)...)
}

// MissionTaskOpenSQL is the same for readers nobody can check.
var MissionTaskOpenSQL = `CASE WHEN EXISTS (SELECT 1 FROM assignments a WHERE a.id=mt.assignment_id AND a.workspace_id=m.workspace_id)
 THEN EXISTS (SELECT 1 FROM assignments a WHERE a.id=mt.assignment_id AND a.workspace_id=m.workspace_id AND ` + AssignmentOpenSQL("a") + `)
 ELSE ` + workSharedSQL("CASE WHEN COALESCE(mt.assignment_id,'')='' THEN m.id END", "NULL", "m.workspace_id") + ` END`
