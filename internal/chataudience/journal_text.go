package chataudience

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Journal entries that store what was said in a chat follow the audience of
// that chat for members, viewers and guests. Owners, admins and managers read
// every entry. Entries that only describe a run (when, who, cost, outcome) stay
// part of the workspace Activity feed.

// delegatedTypesSQL is what one agent asked another to do.
const delegatedTypesSQL = `'peer.conversation','assignment.created','assignment.running','assignment.completed','assignment.failed','assignment.cancelled','assignment.refused'`

const questionTypeSQL = `'peer.escalation'`

// chatTextTypesSQL also has the agent's reply, the captured output of its run
// and the verdict a model writes from both.
const chatTextTypesSQL = `'chat.agent_response','exec.output_chunk','summary.generated',` + delegatedTypesSQL + `,` + questionTypeSQL

// quotingTypesSQL are entries about a run that may quote its chat in one field.
const quotingTypesSQL = `'memory.searched','keeper.request','keeper.decision','hook.blocked','run.started'`

func payloadTextSQL(field string) string {
	return `COALESCE(json_extract(journal_entries.payload,'$.` + field + `'),'')<>''`
}

// quotedTextSQL is an entry of those types that does: the words searched for,
// why an agent wanted a credential and what was decided about it, the message of
// the behavior monitor, and the question a run answers. A Keeper decision that names a rule, and a message of a workspace's
// own hook, are not chat text.
var quotedTextSQL = `(journal_entries.entry_type IN (` + quotingTypesSQL + `) AND (CASE WHEN json_valid(journal_entries.payload) THEN CASE journal_entries.entry_type
 WHEN 'memory.searched' THEN ` + payloadTextSQL("query") + `
 WHEN 'keeper.request' THEN ` + payloadTextSQL("intent") + `
 WHEN 'keeper.decision' THEN ` + payloadTextSQL("intent") + ` OR ` + payloadTextSQL("command") + ` OR (` + payloadTextSQL("reason") + ` AND NOT ` + payloadTextSQL("rule") + `)
 WHEN 'hook.blocked' THEN COALESCE(json_extract(journal_entries.payload,'$.source'),'')='behaviorhook_sampled' AND ` + payloadTextSQL("message") + `
 WHEN 'run.started' THEN ` + payloadTextSQL("question") + ` ELSE 0 END ELSE 0 END
 OR (journal_entries.entry_type='keeper.decision' AND COALESCE(journal_entries.summary,'') LIKE 'credential escalation resolved as % for agent %: %')))`

// routineTextTypesSQL are what the steps of a routine run did: the calls of an
// agent, and a script with its inputs filled in.
const routineTextTypesSQL = `'run.agent_span','exec.command'`

var routineTextSQL = `(journal_entries.entry_type='run.agent_span' OR (journal_entries.entry_type='exec.command' AND COALESCE(` + entryFieldSQL("payload", "kind") + `,'')='script'))`

// routineEntrySQL is an entry that names the routine run it is about.
var routineEntrySQL = `(journal_entries.entry_type LIKE 'pipeline.%' OR ` + routineTextSQL + ` OR (journal_entries.entry_type='summary.generated' AND ` + entryFieldSQL("payload", "pipeline_id") + ` IS NOT NULL))`

// unknownCommandSQL is a command that cannot be told from a script.
const unknownCommandSQL = `(journal_entries.entry_type='exec.command' AND NOT json_valid(COALESCE(journal_entries.payload,'')))`

var chatTextSQL = `(journal_entries.entry_type IN (` + chatTextTypesSQL + `) OR ` + quotedTextSQL + ` OR ` + routineTextSQL + ` OR ` + unknownCommandSQL + `)`

// runStartSQL finds the start of the entry's run. The unary plus keeps SQLite
// on the trace index: without table statistics it would otherwise read every
// run start of the workspace once per entry.
const runStartSQL = `FROM journal_entries started WHERE started.workspace_id=journal_entries.workspace_id
 AND started.trace_id=journal_entries.trace_id AND +started.entry_type='run.started' AND json_valid(started.payload)`

func entryFieldSQL(column, field string) string {
	return `CASE WHEN json_valid(journal_entries.` + column + `) THEN NULLIF(json_extract(journal_entries.` + column + `,'$.` + field + `'),'') END`
}

// handedSourceSQL is an entry whose row (an assignment or a question) names the
// chat. Its own run works in another one.
const handedSourceSQL = `journal_entries.entry_type IN (` + delegatedTypesSQL + `,` + questionTypeSQL + `)`

var assignmentSQL = `FROM assignments a WHERE a.id=` + entryFieldSQL("refs", "assignment_id") + ` AND a.workspace_id=journal_entries.workspace_id`

// sourceSQL is one row about where an entry came from:
//   - chat: the one it names, the one of its approval, assignment or question, or
//     the one of its run,
//   - run: the routine run it is about,
//   - routine, shared: the routine run that one or the chat belongs to, and
//     whether it is the workspace's,
//   - own: the execution origin the entry or its assignment keeps,
//   - origin: the execution origin of a person's chat further up, when that chat
//     started a routine or handed the work on,
//   - person: the chat whose readers decide. For a routine run that is the chat
//     its start carries, not the one the routine was written in. When the run is
//     gone, the entry may still name it.
var sourceSQL = `(SELECT named.chat,named.run,named.routine,named.shared,named.own,named.origin,
  CASE WHEN named.routine IS NOT NULL AND NOT named.shared THEN COALESCE(` + routineRunChatSQL("named.routine", "journal_entries.workspace_id") + `,` + keptChatSQL + `)
   ELSE COALESCE((SELECT NULLIF(o.chat_id,'') FROM execution_origins o WHERE o.id=named.origin AND o.workspace_id=journal_entries.workspace_id),` + keptChatSQL + `,named.chat) END AS person
 FROM (SELECT step.chat,step.run,step.routine,step.shared,step.origin AS own,
   CASE WHEN step.shared THEN NULL ELSE COALESCE(step.origin,(SELECT r.chat_origin_id FROM pipeline_runs r WHERE r.id=step.routine AND r.workspace_id=journal_entries.workspace_id),
    (SELECT m.chat_origin_id FROM missions m WHERE m.id=step.chat AND m.workspace_id=journal_entries.workspace_id)) END AS origin
  FROM (SELECT ran.chat,ran.run,ran.origin,ran.routine,` + RoutineRunSharedSQL("ran.routine", "journal_entries.workspace_id") + ` AS shared
   FROM (SELECT found.chat,found.run,found.origin,COALESCE(found.run,(SELECT c.pipeline_run_id FROM chats c WHERE c.id=found.chat AND c.workspace_id=journal_entries.workspace_id)) AS routine
    FROM (SELECT COALESCE(` + entryFieldSQL("refs", "chat_id") + `,` + entryFieldSQL("payload", "chat_id") + `,
     (SELECT json_extract(aq.payload,'$.correlation.chat_id') FROM approvals_queue aq WHERE aq.id=` + entryFieldSQL("refs", "approval_id") + ` AND aq.workspace_id=journal_entries.workspace_id AND ` + VerifiedRunApprovalSourceSQL + `),
     CASE WHEN ` + handedSourceSQL + ` THEN COALESCE((SELECT NULLIF(a.chat_id,'') ` + assignmentSQL + `),
       (SELECT NULLIF(q.chat_id,'') FROM escalations q WHERE q.id=` + entryFieldSQL("refs", "escalation_id") + ` AND q.workspace_id=journal_entries.workspace_id))
     ELSE (SELECT MAX(NULLIF(json_extract(started.payload,'$.chat_id'),'')) ` + runStartSQL + `) END) AS chat,
    CASE WHEN ` + routineEntrySQL + ` THEN COALESCE(` + entryFieldSQL("payload", "run_id") + `,journal_entries.trace_id) END AS run,
    COALESCE(` + entryFieldSQL("payload", "chat_origin_id") + `,(SELECT a.chat_origin_id ` + assignmentSQL + `),
     (SELECT MAX(NULLIF(json_extract(started.payload,'$.chat_origin_id'),'')) ` + runStartSQL + `)) AS origin) found) ran) step) named) source`

// keptChatSQL is the chat the host wrote into the entry of a routine run that
// does not belong to the workspace. It outlives the run.
var keptChatSQL = entryFieldSQL("payload", RoutineChatKey)

// lostWorkSQL is an entry about an assignment that is gone. What it said about
// its source is gone with it, which is not the same as an entry without one.
var lostWorkSQL = `(` + entryFieldSQL("refs", "assignment_id") + ` IS NOT NULL AND NOT EXISTS (SELECT 1 ` + assignmentSQL + `))`

// sharedSourceSQL is a source that proves to belong to the whole workspace: a
// routine run, work asked for in the app, or work in a chat that is shared (see
// workSharedSQL). A source that is missing proves nothing.
var sharedSourceSQL = `(NOT ` + lostWorkSQL + ` AND ` + keptChatSQL + ` IS NULL AND ((source.chat IS NULL AND source.run IS NOT NULL AND source.shared)
 OR (source.chat IS NULL AND source.run IS NULL AND ` + workOriginSQL("source.origin", "journal_entries.workspace_id") + `)
 OR (source.chat IS NOT NULL AND ` + workSharedSQL("source.chat", "source.own", "journal_entries.workspace_id") + `)))`

var openSourceSQL = `EXISTS (SELECT 1 FROM ` + sourceSQL + ` WHERE ` + sharedSourceSQL + `)`

// readsSourceSQL adds the readers of the chat, the roles that read the whole
// journal and the person who started the routine run.
var readsSourceSQL = `EXISTS (SELECT 1 FROM ` + sourceSQL + ` WHERE ` + chatTextReadSQL("journal_entries.workspace_id", "source.person", "source.person,source.chat") + ` OR ` + sharedSourceSQL + ` OR ` + ownRunSQL("source.routine", "journal_entries.workspace_id") + `)`

// readsJournalSQL is a viewer who reads every entry of the workspace: an owner,
// admin or manager, when it has no chat of a private artifact closed to them. It
// says nothing the source of an entry would not say too. It does not depend on
// the entry, so SQLite works it out once per statement instead of looking up the
// source of every row. Its argument is the viewer.
const readsJournalSQL = `journal_entries.workspace_id IN (SELECT wm.workspace_id FROM workspace_members wm WHERE wm.user_id=?
 AND wm.access_mode='trusted' AND wm.role IN ('OWNER','ADMIN','MANAGER')
 AND NOT EXISTS (SELECT 1 FROM chats c WHERE c.workspace_id=wm.workspace_id AND NOT ` + PrivateArtifactContextSQL + `))`

func readsSourceArgs(user string) []any {
	return append(append([]any{user}, chatTextReadArgs(user)...), user)
}

// JournalTextReadSQL is an entry the viewer may see at all.
var JournalTextReadSQL = `(` + readsJournalSQL + ` OR NOT ` + chatTextSQL + ` OR ` + readsSourceSQL + `)`

func JournalTextReadArgs(user string) []any { return readsSourceArgs(user) }

// Some entries tell everybody that something happened and hold chat text in one
// place. The error of a run can be what the agent answered, because on a failed
// turn some CLIs report their answer as the reason. A waiting approval names
// its reason in the summary. The progress of a routine run previews its inputs
// and outputs. The record of a notification repeats its title, which can be the
// name of a chat or what an agent asked. A command names the chat, its prompt and
// what was run. The fact stays, the text follows the chat.
const (
	errorTypesSQL   = `'run.completed','run.failed','run.cancelled','run.timeout'`
	approvalTypeSQL = `'approval.requested'`
	// openNoticesSQL are the categories whose titles name only issues, pages or
	// the installation itself.
	openNoticesSQL = `'issues.created','issues.state','issues.assigned','issues.comment','agents.budget','system.health','system.migration','pages.stale'`
)

var noticeTitleSQL = `(journal_entries.entry_type LIKE 'notification.%' AND ` + entryFieldSQL("payload", "title") + ` IS NOT NULL AND COALESCE(` + entryFieldSQL("payload", "category") + `,'') NOT IN (` + openNoticesSQL + `))`

var partTextSQL = `(journal_entries.entry_type IN (` + approvalTypeSQL + `,'exec.command') OR (journal_entries.entry_type IN (` + errorTypesSQL + `) AND ` + entryFieldSQL("payload", "error_message") + ` IS NOT NULL)
 OR (journal_entries.entry_type LIKE 'pipeline.%' AND COALESCE(` + entryFieldSQL("payload", "inputs_preview") + `,` + entryFieldSQL("payload", "output_preview") + `,` + entryFieldSQL("payload", "error_message") + `,` + entryFieldSQL("payload", "error_message_preview") + `,` + entryFieldSQL("payload", "reason") + `) IS NOT NULL) OR ` + noticeTitleSQL + `)`

// namesChatSQL is an entry that says which chat it is about.
var namesChatSQL = func() string {
	var named []string
	for _, column := range []string{"refs", "payload"} {
		for _, field := range journal.ChatIDFields {
			value := entryFieldSQL(column, field)
			if field == "session_id" {
				types := make([]string, len(journal.SessionIsChatTypes))
				for i, entryType := range journal.SessionIsChatTypes {
					types[i] = "'" + string(entryType) + "'"
				}
				value = `CASE WHEN journal_entries.entry_type IN (` + strings.Join(types, ",") + `) THEN ` + value + ` END`
			}
			named = append(named, value)
		}
	}
	return `(COALESCE(` + strings.Join(named, ",") + `) IS NOT NULL)`
}()

// JournalTextWithheldSQL is true for an entry the viewer gets without its text
// and without the chat it names, see journal.WithholdText.
var JournalTextWithheldSQL = `(NOT ` + readsJournalSQL + ` AND (` + partTextSQL + ` OR ` + namesChatSQL + `) AND NOT ` + readsSourceSQL + `)`

// partTextWithheldSQL leaves out the entries that only name the chat: seeing
// them is not reading it. Its arguments are JournalTextWithheldArgs.
var partTextWithheldSQL = `(NOT ` + readsJournalSQL + ` AND ` + partTextSQL + ` AND NOT ` + readsSourceSQL + `)`

func JournalTextWithheldArgs(user string) []any { return readsSourceArgs(user) }

// JournalText is what an entry about to be broadcast says about its source.
type JournalText struct {
	WorkspaceID, EntryType, TraceID, MissionID, Summary string
	Refs, Payload                                       map[string]any
}

func mayHoldChatText(entryType string) bool {
	return strings.HasPrefix(entryType, "pipeline.") || strings.HasPrefix(entryType, "notification.") ||
		strings.Contains(chatTextTypesSQL+`,`+quotingTypesSQL+`,`+errorTypesSQL+`,`+approvalTypeSQL+`,`+routineTextTypesSQL, "'"+entryType+"'")
}

// EventMayBeClosed reports whether an entry of the type can be one that not
// everybody in the workspace reads, see Audience. The type alone does not say
// that a given entry is.
func EventMayBeClosed(entryType string) bool {
	return mayHoldChatText(entryType) || strings.HasPrefix(entryType, "approval.") || strings.HasPrefix(entryType, "escalation.")
}

// IsOpen reports whether the entry may go to every member of the workspace at
// once, and whether it may with its text.
func (t JournalText) IsOpen(ctx context.Context, db Queryer) (entry, text bool, err error) {
	if !mayHoldChatText(t.EntryType) {
		return true, true, nil
	}
	err = t.query(ctx, db, `NOT `+chatTextSQL+` OR `+openSourceSQL+`, NOT `+partTextSQL+` OR `+openSourceSQL, &entry, &text)
	return entry, text, err
}

// NamesClosedChat reports whether the entry says which chat it is about although
// that chat is not open to the workspace.
func (t JournalText) NamesClosedChat(ctx context.Context, db Queryer) (closed bool, err error) {
	if t.namedChat() == "" {
		return false, nil
	}
	err = t.query(ctx, db, namesChatSQL+` AND NOT `+openSourceSQL, &closed)
	return closed, err
}

func (t JournalText) namedChat() string {
	if named := append(journal.ChatIDs(journal.EntryType(t.EntryType), t.Refs), journal.ChatIDs(journal.EntryType(t.EntryType), t.Payload)...); len(named) > 0 {
		return named[0]
	}
	return ""
}

// query selects about the entry as if it were a row of journal_entries.
func (t JournalText) query(ctx context.Context, db Queryer, selected string, out ...any) error {
	refs, err := json.Marshal(t.Refs)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(t.Payload)
	if err != nil {
		return err
	}
	return db.QueryRowContext(ctx, strings.ReplaceAll(`SELECT `+selected, "journal_entries.", "e.")+
		` FROM (SELECT ? AS workspace_id,? AS entry_type,NULLIF(?,'') AS trace_id,NULLIF(?,'') AS mission_id,? AS refs,? AS payload,? AS summary) e`,
		t.WorkspaceID, t.EntryType, t.TraceID, t.MissionID, string(refs), string(payload), t.Summary).Scan(out...)
}
