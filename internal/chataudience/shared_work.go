package chataudience

import "strings"

// Work on an issue is open to every member only when something says it is. An
// empty origin says nothing: it was left empty for all work that had finished
// before origins were kept, whoever asked for it.

// originsKeptSQL is a time since which this installation writes down which chat
// asked for a piece of work. Without the record of that upgrade there is none.
func originsKeptSQL(at string) string {
	return `COALESCE(julianday(` + at + `)>=(SELECT julianday(kept.applied_at) FROM _migrations kept WHERE kept.version=20261013174958),0)`
}

// openChatSQL is a chat c that the host opened for a schedule or a webhook of an
// agent. The chat of an issue is not one: the issue decides. Nor is the chat of
// a routine step, which its run decides, or one an agent was given for work of
// somebody else. When retention deletes a run that belonged to the workspace, it
// leaves an empty step in the chats of its steps; one that is gone otherwise
// leaves the name of the step or nothing, which proves nothing.
const openChatSQL = `(c.created_by IS NULL AND COALESCE(c.mode,'')<>'MISSION' AND c.pipeline_run_id IS NULL
 AND ((c.origin IN ('CRON','WEBHOOK') AND c.pipeline_step_id IS NULL) OR (c.origin='ROUTINE' AND c.pipeline_step_id='')))`

// routineChatSQL is a chat c of a routine step.
const routineChatSQL = `(c.created_by IS NULL AND COALESCE(c.mode,'')<>'MISSION' AND c.origin='ROUTINE' AND c.pipeline_run_id IS NOT NULL)`

// openMachineChatSQL is a chat c that no person opened and whose work belongs to
// the workspace, so reading it is not reading somebody's private chat.
var openMachineChatSQL = `COALESCE((` + openChatSQL + ` OR (` + routineChatSQL + ` AND ` + RoutineRunSharedSQL("c.pipeline_run_id", "c.workspace_id") + `)
 OR (c.created_by IS NULL AND EXISTS (SELECT 1 FROM missions issue WHERE issue.id=c.id AND +issue.workspace_id=c.workspace_id AND ` + MissionSharedSQL("issue") + `))),0)`

// issueSharedTemplate is an issue that a person wrote for everybody, that a
// recurring issue repeated or that the watch of a page opened, since origins are
// kept. Nobody may have asked for work on it from a chat: a later start in the
// app replaces the origin of the issue, not what was said before it.
const issueSharedTemplate = `(@kept@ AND (@m@.chat_origin_id IS NULL OR @work@)
 AND NOT EXISTS (SELECT 1 FROM assignments asked WHERE asked.chat_id=@m@.id AND +asked.workspace_id=@m@.workspace_id AND asked.chat_origin_id IS NOT NULL AND NOT @askedWork@)
 AND ((@m@.authored_via='user_api' AND COALESCE(@m@.created_by_user_id,'')<>'' AND COALESCE(@m@.author_chat_id,'')='')
  OR (@m@.authored_via='recurring' AND @m@.chat_origin_id IS NOT NULL)
  OR EXISTS (SELECT 1 FROM page_panel_alerts alert WHERE alert.issue_id=@m@.id)@run@))`

func issueSharedSQL(m, run string) string {
	return strings.NewReplacer("@kept@", originsKeptSQL(m+".created_at"), "@work@", workOriginSQL(m+".chat_origin_id", m+".workspace_id"),
		"@askedWork@", workOriginSQL("asked.chat_origin_id", "asked.workspace_id"), "@m@", m, "@run@", run).Replace(issueSharedTemplate)
}

// startedIssueSharedSQL is the issue m a routine run was started from. An issue
// that a run opened does not count: that run would have to be looked up again.
func startedIssueSharedSQL(m string) string { return issueSharedSQL(m, "") }

// MissionSharedSQL is an issue or mission m whose work belongs to the workspace.
// It also counts when an agent opened it in a chat of a schedule, a webhook or a
// shared routine run.
func MissionSharedSQL(m string) string {
	return issueSharedSQL(m, `
  OR (`+m+`.authored_via='agent_tool_call' AND EXISTS (SELECT 1 FROM chats c WHERE c.id=`+m+`.author_chat_id AND +c.workspace_id=`+m+`.workspace_id
   AND (`+openChatSQL+` OR (`+routineChatSQL+` AND `+RoutineRunSharedSQL("c.pipeline_run_id", "c.workspace_id")+`))))`)
}

// workSharedSQL is work done in a chat that belongs to the workspace. own is the
// origin the work itself keeps, NULL when it keeps none. All are SQL expressions
// of the enclosing query, which may call its mission m, so this one is issue.
func workSharedSQL(chat, own, workspace string) string {
	work := workOriginSQL(own, workspace)
	return `(EXISTS (SELECT 1 FROM missions issue WHERE issue.id=` + chat + ` AND +issue.workspace_id=` + workspace + ` AND CASE WHEN ` + own + ` IS NOT NULL THEN ` + work + ` ELSE ` + MissionSharedSQL("issue") + ` END)
 OR EXISTS (SELECT 1 FROM chats c WHERE c.id=` + chat + ` AND +c.workspace_id=` + workspace + ` AND ((` + openChatSQL + ` AND (` + own + ` IS NULL OR ` + work + `))
  OR (` + routineChatSQL + ` AND ` + RoutineRunSharedSQL("c.pipeline_run_id", workspace) + `))))`
}
