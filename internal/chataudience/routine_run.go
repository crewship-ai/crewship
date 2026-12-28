package chataudience

import (
	"context"
	"strings"
)

// How a routine run was started decides who reads it, not its chat_origin_id
// alone: a routine written in a chat passes that origin on to every later run,
// and those a person, a schedule or a webhook started belong to the workspace. A
// run an agent called carries what was said to that agent, a run an automation
// started what its event said, and a run of an issue what the issue was asked
// for. So do the runs called or repeated from them.

// workOriginSQL is an origin of work on an issue, which every member may open.
// Work asked for in a chat or a channel has another kind.
func workOriginSQL(id, workspace string) string {
	return `EXISTS (SELECT 1 FROM execution_origins work WHERE work.id=` + id + ` AND +work.workspace_id=` + workspace + ` AND work.chat_id=''
 AND json_valid(work.human_authority) AND json_extract(work.human_authority,'$.kind') IN ('web_issue','web_recurring'))`
}

// startedByPersonSQL is a run somebody started with inputs of their own.
const startedByPersonSQL = `(COALESCE(root.invoking_user_id,'')<>'' AND COALESCE(root.invoking_agent_id,'')='')`

// startIssueSQL is the issue a run was started from, by identifier or id.
const startIssueSQL = `FROM missions m WHERE m.workspace_id=root.workspace_id AND (m.identifier=root.triggered_by_id OR m.id=root.triggered_by_id)`

// plannedStartSQL is a scheduled run that a person, a schedule or a planned
// single start is behind.
const plannedStartSQL = `(` + startedByPersonSQL + `
  OR EXISTS (SELECT 1 FROM pipeline_schedules planned WHERE planned.id=root.triggered_by_id AND +planned.workspace_id=root.workspace_id)
  OR EXISTS (SELECT 1 FROM pending_runs planned WHERE planned.id=root.triggered_by_id AND +planned.workspace_id=root.workspace_id AND planned.triggered_via='schedule'))`

// sharedStartSQL is a start that proves the run belongs to the workspace. The
// name of the start alone does not: the column takes any text, and a queued run
// of an automation was once written down as scheduled. A schedule and a planned
// single start have a row of their own.
var sharedStartSQL = `CASE root.triggered_via
 WHEN 'manual' THEN ` + startedByPersonSQL + `
 WHEN 'webhook' THEN 1
 WHEN 'wake_check' THEN 1
 WHEN 'schedule' THEN ` + plannedStartSQL + `
 WHEN 'issue' THEN ` + startedByPersonSQL + ` AND EXISTS (SELECT 1 ` + startIssueSQL + ` AND ` + startedIssueSharedSQL("m") + `)
 WHEN 'automation' THEN COALESCE(` + firedEventSQL("root", "open") + `,0)=1
 WHEN 'call_pipeline' THEN ` + workOriginSQL("root.chat_origin_id", "root.workspace_id") + ` ELSE 0 END`

func originChatSQL(origin, workspace string) string {
	return `(SELECT NULLIF(o.chat_id,'') FROM execution_origins o WHERE o.id=` + origin + ` AND +o.workspace_id=` + workspace + `)`
}

// startChatSQL is the chat whose text such a run carries.
var startChatSQL = `CASE root.triggered_via
 WHEN 'automation' THEN ` + firedEventSQL("root", "chat") + `
 WHEN 'issue' THEN (SELECT ` + originChatSQL("m.chat_origin_id", "m.workspace_id") + ` ` + startIssueSQL + ` LIMIT 1)
 WHEN 'call_pipeline' THEN ` + originChatSQL("root.chat_origin_id", "root.workspace_id") + ` END`

func routineRunParentSQL(run string) string {
	return `CASE WHEN COALESCE(` + run + `.replay_of,'')<>'' THEN ` + run + `.replay_of WHEN ` + run + `.triggered_via='call_pipeline' THEN NULLIF(` + run + `.triggered_by_id,'') END`
}

// startOfRunSQL selects from the run at the start of a line, root. It follows a
// called run and a replay to the run they came from. When that run is gone there
// is no row. CROSS JOIN and the unary plus keep SQLite on the primary keys.
func startOfRunSQL(selected, id, workspace string) string {
	return `(WITH RECURSIVE line(id,parent) AS (
  SELECT first.id,` + routineRunParentSQL("first") + ` FROM pipeline_runs first WHERE first.id=` + id + ` AND +first.workspace_id=` + workspace + `
  UNION SELECT next.id,` + routineRunParentSQL("next") + ` FROM line CROSS JOIN pipeline_runs next ON next.id=line.parent AND +next.workspace_id=` + workspace + `)
 SELECT ` + selected + ` FROM line CROSS JOIN pipeline_runs root ON root.id=line.id WHERE line.parent IS NULL LIMIT 1)`
}

// RoutineRunSharedSQL is a routine run proven to belong to the workspace. id and
// workspace are SQL expressions of the enclosing query.
func RoutineRunSharedSQL(id, workspace string) string {
	return `COALESCE(` + startOfRunSQL(sharedStartSQL, id, workspace) + `,0)`
}

// routineRunChatSQL is the chat whose readers decide about any other run.
func routineRunChatSQL(id, workspace string) string {
	return startOfRunSQL(startChatSQL, id, workspace)
}

// chatTextReadSQL is a viewer who may read what was said in a chat: owners,
// admins and managers, and the readers of the chat itself. A role does not open
// the chat of a private artifact. person is the chat whose readers decide, chats
// are the ones a private artifact is looked for in.
func chatTextReadSQL(workspace, person, chats string) string {
	return `(EXISTS (SELECT 1 FROM workspace_members wm WHERE wm.workspace_id=` + workspace + ` AND wm.user_id=?
  AND wm.access_mode='trusted' AND wm` + oversightRolesSQL + `
  AND NOT EXISTS (SELECT 1 FROM chats c WHERE c.id IN (` + chats + `) AND +c.workspace_id=` + workspace + ` AND NOT ` + PrivateArtifactContextSQL + `))
 OR EXISTS (SELECT 1 FROM chats c WHERE c.id=` + person + ` AND +c.workspace_id=` + workspace + ` AND ` + VisibleSQL + `))`
}

func chatTextReadArgs(userID string) []any { return append([]any{userID}, Args(userID)...) }

// ownRunSQL is a run the viewer started themselves. Repeating somebody else's
// run does not make its text theirs. Its argument is the viewer.
func ownRunSQL(id, workspace string) string {
	return `EXISTS (SELECT 1 FROM pipeline_runs own WHERE own.id=` + id + ` AND +own.workspace_id=` + workspace + ` AND own.invoking_user_id=? AND COALESCE(own.replay_of,'')='')`
}

// RoutineRunReadSQL is a routine run whose inputs, outputs and errors the viewer
// may read: one of the workspace, one they started themselves, or one from a
// chat they may read. Its arguments are RoutineRunReadArgs.
func RoutineRunReadSQL(id, workspace string) string {
	person := routineRunChatSQL(id, workspace)
	return `(` + chatTextReadSQL(workspace, person, person) + `
 OR ` + ownRunSQL(id, workspace) + `
 OR ` + RoutineRunSharedSQL(id, workspace) + `)`
}

func RoutineRunReadArgs(userID string) []any { return append(chatTextReadArgs(userID), userID) }

// CanReadRoutineRun answers the same for one run. A run that does not exist is
// for the caller's own lookup to report.
func CanReadRoutineRun(ctx context.Context, db Queryer, workspaceID, runID, userID string) (bool, error) {
	return allowsRoutineRun(ctx, db, RoutineRunReadSQL("asked.id", "asked.workspace_id"), workspaceID, runID, userID)
}

// CanChangeRoutineRun reports whether the viewer may repeat a run or pass
// something into it. A manager reads the text of a chat and does not act on it.
func CanChangeRoutineRun(ctx context.Context, db Queryer, workspaceID, runID, userID string) (bool, error) {
	return allowsRoutineRun(ctx, db, strings.ReplaceAll(RoutineRunReadSQL("asked.id", "asked.workspace_id"), `wm`+oversightRolesSQL, `wm`+actingRolesSQL), workspaceID, runID, userID)
}

func allowsRoutineRun(ctx context.Context, db Queryer, rule, workspaceID, runID, userID string) (bool, error) {
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM pipeline_runs asked WHERE asked.id=? AND asked.workspace_id=? AND NOT `+rule+`)`,
		append([]any{runID, workspaceID}, RoutineRunReadArgs(userID)...)...).Scan(&allowed)
	return allowed, err
}

// RoutineRunIsShared reports whether the text of a run may leave for a channel
// that has no reader to check. A run that is gone is not.
func RoutineRunIsShared(ctx context.Context, db Queryer, workspaceID, runID string) (bool, error) {
	var shared bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pipeline_runs asked WHERE asked.id=? AND asked.workspace_id=? AND `+RoutineRunSharedSQL("asked.id", "asked.workspace_id")+`)`,
		runID, workspaceID).Scan(&shared)
	return shared, err
}
