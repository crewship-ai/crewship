package chataudience

import (
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Some items of the Inbox repeat what a run or a colleague said. The item itself
// is for everybody it is addressed to; its text only for those who may read
// where it comes from now, whoever it was written for and whenever. Everybody
// else gets a general sentence. Reading through a role is recorded, and an item
// shown in a list is not, so a role gets the link to the run and no text.

// InboxText is how much of an item its reader gets.
type InboxText int

const (
	// InboxTextWithheld is a general sentence that does not say where the item
	// comes from.
	InboxTextWithheld InboxText = iota
	// InboxTextBehindLink is a general sentence and the run, which the reader may
	// open. Opening it is recorded.
	InboxTextBehindLink
	// InboxTextShown is the item as it was written.
	InboxTextShown
	// InboxTextFacts is a card of the Keeper: who asked for what and how risky it
	// was judged, all from fixed values. See KeeperFacts.
	InboxTextFacts
)

const inboxPayload = `CASE WHEN json_valid(item.payload_json) THEN item.payload_json ELSE '{}' END`

// inboxRunSQL is the run or the assignment that wrote the text. A card that
// several runs shared keeps the key of the first one and the text of the last
// one, and the last one is what its context names. A routine message has to
// agree with its own key.
const inboxRunSQL = `CASE item.kind WHEN 'run_needs_human' THEN json_extract(` + inboxPayload + `,'$.context.run')
 WHEN 'message' THEN CASE WHEN instr(item.source_id,json_extract(` + inboxPayload + `,'$.pipeline_run_id')||':')=1 THEN json_extract(` + inboxPayload + `,'$.pipeline_run_id') END END`

// What the Keeper wrote about a call or a request can repeat anything an agent
// was working on, and the card does not say in which chat. Nobody can be shown
// to have a right to it, whatever their role. Its test and its health alarm are
// about the Keeper itself.
const inboxKeeperSQL = `(item.sender_type='system' AND substr(item.sender_id,1,6)='keeper' AND item.kind IN ('escalation','message','memory_consolidation')
 AND substr(item.source_id,1,11)<>'keepertest_' AND substr(item.source_id,1,13)<>'keeperhealth_')`

var (
	keeperTools = journal.KeeperTools
	// keeperRulings are the values of a verdict.
	keeperRulings = []string{"ALLOW", "WARN", "ESCALATE", "DENY"}
	// keeperFacts are the values of a card that the host set. The words of an
	// agent or a model are in none of them.
	keeperFacts = []string{"request_id", "request_type", "agent_id", "agent_name", "credential_id", "credential_name", "security_level", "risk_score",
		"skill_id", "crew_id", "overall_score", "contradiction_count", "auto_consolidate", "policy_decision", "should_block", "self_learning_gate"}
)

// KeeperFacts is what a card of the Keeper keeps of its payload.
func KeeperFacts(payload map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range keeperFacts {
		if v, ok := payload[key]; ok {
			out[key] = v
		}
	}
	for key, known := range map[string][]string{"tool_name": keeperTools, "decision": keeperRulings} {
		if v, _ := payload[key].(string); slices.Contains(known, v) {
			out[key] = v
		}
	}
	return out
}

const shownPayload = `CASE WHEN json_valid(shown.payload_json) THEN shown.payload_json ELSE '{}' END`

// keeperNameSQL is the current name of what a card is about.
func keeperNameSQL(table, key, other string) string {
	return `COALESCE((SELECT named.name FROM ` + table + ` named WHERE named.id=json_extract(` + shownPayload + `,'$.` + key + `')),'` + other + `')`
}

// keeperTitleSQL is the title of a card of the Keeper. The one of a request for
// a credential, or for a command with one, is made of names and the risk.
var keeperTitleSQL = `CASE WHEN shown.sender_id='keeper' AND json_extract(` + shownPayload + `,'$.request_type') IN ('access','execute') THEN shown.title
 WHEN shown.sender_id='keeper_behavior' THEN 'Behavior monitor: '||` + keeperNameSQL("agents", "agent_id", "an agent") + `||' on '||
  CASE WHEN json_extract(` + shownPayload + `,'$.tool_name') IN ('` + strings.Join(keeperTools, "','") + `') THEN json_extract(` + shownPayload + `,'$.tool_name') ELSE 'a tool' END||
  CASE WHEN json_extract(` + shownPayload + `,'$.decision') IN ('` + strings.Join(keeperRulings, "','") + `') THEN ' ('||json_extract(` + shownPayload + `,'$.decision')||')' ELSE '' END
 WHEN shown.sender_id LIKE 'keeper_skill%' THEN 'Skill review: '||` + keeperNameSQL("skills", "skill_id", "a skill") + `
 WHEN shown.sender_id LIKE 'keeper_memory%' THEN 'Memory health: '||` + keeperNameSQL("crews", "crew_id", "a crew") + `
 WHEN shown.sender_id LIKE 'keeper_negative%' THEN 'Negative learning: '||` + keeperNameSQL("agents", "agent_id", "an agent") + `
 ELSE 'The Keeper needs your attention' END`

// fullReaderSQL is a reader who is not a guest of the workspace.
const fullReaderSQL = `EXISTS (SELECT 1 FROM workspace_members reader WHERE reader.workspace_id=item.workspace_id AND reader.user_id=viewer.id AND reader.access_mode='trusted')`

// ofViewer binds a rule to the reader of the enclosing query.
func ofViewer(rule string) string { return strings.ReplaceAll(rule, "?", "viewer.id") }

var (
	// A run that retention deleted left its origin on the item.
	inboxRunSharedSQL = `(` + RoutineRunSharedSQL("item.text_run", "item.workspace_id") + ` OR ` + keptOriginSQL("item", "shared") + ` IS 1)`
	inboxRunChatSQL   = `COALESCE(` + routineRunChatSQL("item.text_run", "item.workspace_id") + `,` + keptOriginSQL("item", "chat") + `)`
	inboxRunTextSQL   = `(` + inboxRunSharedSQL + ` OR ` + ofViewer(personally(chatTextReadSQL("item.workspace_id", inboxRunChatSQL, inboxRunChatSQL))) + `)`
	inboxRunOpenSQL   = `EXISTS (SELECT 1 FROM pipeline_runs asked WHERE asked.id=item.text_run AND +asked.workspace_id=item.workspace_id) AND ` + ofViewer(RoutineRunReadSQL("item.text_run", "item.workspace_id"))

	inboxAssignmentSQL     = `EXISTS (SELECT 1 FROM assignments a WHERE a.id=item.text_run AND +a.workspace_id=item.workspace_id AND ` + ofViewer(AssignmentReadSQL("a")) + `)`
	inboxAssignmentTextSQL = personally(inboxAssignmentSQL)

	// inboxTextSQL is the InboxText of an item. A routine message to one person was
	// meant for them, so a guest gets it too when its run belongs to the workspace.
	inboxTextSQL = `CASE
 WHEN item.kind='run_needs_human' THEN CASE WHEN NOT ` + fullReaderSQL + ` THEN 0
  WHEN ` + inboxRunTextSQL + ` OR ` + inboxAssignmentTextSQL + ` THEN 2
  WHEN (` + inboxRunOpenSQL + `) OR ` + inboxAssignmentSQL + ` THEN 1 ELSE 0 END
 WHEN item.kind='message' AND CASE WHEN json_valid(item.payload_json) THEN json_extract(item.payload_json,'$.subkind') IS 'routine_update' ELSE item.sender_type IS 'pipeline' END THEN
  CASE WHEN ` + fullReaderSQL + ` THEN CASE WHEN ` + inboxRunTextSQL + ` THEN 2 WHEN ` + inboxRunOpenSQL + ` THEN 1 ELSE 0 END
  WHEN item.target_user_id=viewer.id AND ` + inboxRunSharedSQL + ` THEN 2 ELSE 0 END
 WHEN item.kind='message' AND substr(item.source_id,1,11)='issue-work:' THEN CASE WHEN ` + fullReaderSQL + ` THEN 2 ELSE 0 END
 WHEN ` + inboxKeeperSQL + ` THEN 3
 ELSE 2 END`

	// inboxForReaderSQL is InboxForReader around the items it is given.
	//
	// LIMIT -1 limits nothing. It keeps SQLite from copying the whole rule for the
	// text into every place that names a column of the item, which made it decide
	// again for each of them and take seconds to prepare a query with filters.
	inboxForReaderSQL = [2]string{`(SELECT shown.id,shown.workspace_id,shown.kind,shown.source_id,shown.target_user_id,shown.target_role,
 shown.sender_type,shown.sender_id,shown.state,shown.priority,shown.blocking,shown.thread_key,shown.attention_class,shown.actions_json,
 shown.read_at,shown.resolved_at,shown.resolved_by_user_id,shown.resolved_action,shown.created_at,shown.updated_at,shown.text_access,
 CASE WHEN shown.text_access=2 THEN shown.title WHEN shown.text_access=3 THEN ` + keeperTitleSQL + ` WHEN shown.kind='run_needs_human' THEN 'A run needs your input'
  WHEN substr(shown.source_id,1,11)='issue-work:' THEN 'Work was handed to you' ELSE 'A routine sent you a message' END AS title,
 CASE shown.text_access WHEN 2 THEN shown.body_md WHEN 1 THEN 'Open the run to read what it says.'
  WHEN 3 THEN CASE WHEN shown.sender_id LIKE 'keeper_negative%' THEN 'What it learned can repeat private work, so it cannot be read here. There is nothing to approve: closing this card changes nothing.'
   ELSE 'What the Keeper wrote about it can repeat private work, so it is not shown here.' END
  ELSE CASE WHEN substr(shown.source_id,1,11)='issue-work:' OR ` + inboxOriginKnownSQL + ` THEN 'What it says comes from work you cannot open.'
   ELSE 'Crewship cannot verify access to the original work, so this message is hidden.' END END AS body_md,
 CASE WHEN shown.text_access=0 THEN NULL ELSE shown.sender_name END AS sender_name,
 CASE WHEN shown.text_access IN (2,3) THEN shown.payload_json
  WHEN shown.kind='run_needs_human' THEN CASE WHEN shown.text_access=1 THEN json_object('context',json_object('run',shown.text_run),'receipt',json_extract(CASE WHEN json_valid(shown.payload_json) THEN shown.payload_json ELSE '{}' END,'$.receipt')) ELSE '{}' END
  WHEN substr(shown.source_id,1,11)='issue-work:' THEN '{}'
  WHEN shown.text_access=1 THEN json_object('subkind','routine_update','pipeline_run_id',shown.text_run) ELSE json_object('subkind','routine_update') END AS payload_json
 FROM (SELECT item.*,` + inboxTextSQL + ` AS text_access FROM (SELECT item.*,` + inboxRunSQL + ` AS text_run FROM (`, `) item) item CROSS JOIN (SELECT ? AS id) viewer LIMIT -1) shown) AS inbox_items`}
)

// InboxForReader stands in for the table inbox_items in a query that shows or
// searches its text: title, body and sender are what the reader gets, so a
// search cannot find what the item does not say. The payload of a Keeper card is
// whole and has to go through KeeperFacts. text_access is the InboxText. It does
// not decide who gets an item.
//
// items is a query for the rows of inbox_items to read, and should be as narrow
// as it can: the text is decided for each of them. The arguments are those of
// items and then the reader.
func InboxForReader(items string) string {
	return inboxForReaderSQL[0] + items + inboxForReaderSQL[1]
}
