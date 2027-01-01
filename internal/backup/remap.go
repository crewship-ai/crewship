package backup

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"
)

// sqlIdentifierRe is the conservative SQLite identifier shape:
// leading letter / underscore, then letters / digits / underscores.
// Used to gate every string interpolated into DDL/PRAGMA contexts
// where the SQL driver cannot parametrise the value (PRAGMA names
// are not parameter-bindable). Today every caller of this validator
// passes a constant from BackupTables, but pinning the contract here
// keeps a future caller that forwards external input from opening a
// SQL-injection vector by accident.
var sqlIdentifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// remapCounter is the monotonic counter portion of backup-generated
// CUIDs. Kept package-local so it does not collide with the one in
// internal/api; the formats are compatible either way.
var remapCounter atomic.Uint64

// nonRemappablePKTables enumerates BackupTables entries whose primary
// keys must NOT be regenerated during --as-workspace / --as-crew
// remap. These tables are globally namespaced and have a UNIQUE
// constraint on a human-readable column the bundle and target both
// own — so regenerating the PK in the dump and INSERT OR IGNOREing
// the row collides on that UNIQUE constraint, drops the bundle row,
// and leaves dependent FK rows pointing at the new id (which never
// landed). See RemapIDs pass 1 for the full failure-mode write-up.
//
// The list intentionally stays small: only tables where a stable id
// is correct AND a constraint blocks the renamed-id workaround.
// workspaces/crews/agents/etc. are per-workspace and the whole point
// of --as-workspace is to fork them under new ids, so they remain
// remappable.
var nonRemappablePKTables = map[string]bool{
	// Skills have UNIQUE(name) and UNIQUE(slug). Bundled skills
	// (skill_coding_01, skill_research_01, …) are seeded on every
	// boot by SeedBundledSkills with stable IDs; the target row
	// already exists when restore lands.
	"skills": true,
	// Users have UNIQUE(email). An admin restoring to an instance
	// where their email is already provisioned would otherwise lose
	// the bundle's user row to the UNIQUE collision.
	"users": true,
}

// newRemapCUID produces a lowercase CUID-shaped string suitable for
// every primary-key column Crewship uses. The format matches
// internal/api.generateCUID (`c<base36 ts><4-hex counter><8-hex rand>`)
// so a remapped row is indistinguishable at a glance from a row that
// came out of the normal API paths.
//
// Direct byte-append into a stack buffer — the previous
// fmt.Sprintf + manual base36-prepend + hex.EncodeToString(..)[:8]
// version paid ~20 heap allocations per ID on the restore hot path.
func newRemapCUID() string {
	ts := time.Now().UnixMilli()
	c := remapCounter.Add(1)
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		// On RNG failure salt the random slot with counter + ts so
		// collisions are still astronomically unlikely for a single
		// restore batch.
		b[0] = byte(c >> 24)
		b[1] = byte(c >> 16)
		b[2] = byte(ts >> 8)
		b[3] = byte(ts)
	}

	// "c" + base36(ts) (~8 chars) + %04x counter + 8 hex chars = ≤ 21 chars;
	// 32-byte stack buffer is ample.
	var buf [32]byte
	out := append(buf[:0], 'c')
	out = strconv.AppendInt(out, ts, 36)
	tail := c % 65536
	const hexdigits = "0123456789abcdef"
	out = append(out,
		hexdigits[(tail>>12)&0xF],
		hexdigits[(tail>>8)&0xF],
		hexdigits[(tail>>4)&0xF],
		hexdigits[tail&0xF],
	)
	out = hex.AppendEncode(out, b)
	return string(out)
}

// virtualForeignKeys names columns that are foreign keys in INTENT but carry
// no REFERENCES clause in the schema, so `PRAGMA foreign_key_list` — and
// therefore RemapIDs pass 2 — never sees them.
//
// A missing REFERENCES clause is not a licence to leave the value alone. Pass
// 1 regenerates the row's own primary key regardless, so a forked restore
// INSERTs a brand-new row that still points at the SOURCE workspace: the fork
// cannot see it, and the source's audit state silently grows a duplicate. That
// is exactly what happened to journal_chain_checkpoints (#2226).
//
// Keep this list to columns whose remap is genuinely required for correctness,
// and add the real FK in a migration when one becomes possible — this map is a
// bridge over a schema gap, not a substitute for the schema.
var virtualForeignKeys = map[string][]foreignKeyEdge{
	"agent_user_preferences": {{column: "chat_id", refTable: "chats", refColumn: "id"}, {column: "feedback_id", refTable: "message_feedback", refColumn: "id"}},
	// artifact_project_comments.task_id (20261027175100) is a bare TEXT
	// back-reference to the send-to-agent task. Pass 1 remints the task's id
	// on a fork; every hand-off reader and the dispatch UPDATE join
	// t.id=c.task_id, so a stale value hides the pending feedback for good.
	"artifact_project_comments":         {{column: "task_id", refTable: "artifact_project_comment_tasks", refColumn: "id"}},
	"execution_origins":                 {{column: "chat_id", refTable: "chats", refColumn: "id"}},           // historical TEXT; follow an extant chat on fork
	"page_question_holds":               {{column: "chat_id", refTable: "chats", refColumn: "id"}},           // matched against execution_origins.chat_id
	"issue_mutation_outbox":             {{column: "mission_id", refTable: "missions", refColumn: "id"}},     // historical audit target; an absent issue is valid
	"pending_runs":                      {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}}, // legacy bare TEXT; queued provenance must follow its fork
	"workspace_conversation_messages":   {{column: "subject_agent_id", refTable: "agents", refColumn: "id"}},
	"workspace_conversation_agent_jobs": {{column: "assignment_id", refTable: "assignments", refColumn: "id"}},
	// journal_chain_checkpoints.workspace_id (v152,
	// migrate_consts_v152_journal_hash_chain.go) is a bare TEXT column:
	// the table stores removed (seq, hash) JSON rather than row refs, so
	// it was written with no FK anywhere. Its workspace_id still has to
	// follow the fork, or the signed record of a legitimate compaction
	// stays behind and the gap it covered reads as a malicious mid-chain
	// delete in the new workspace.
	//
	// Re-pointing the column is necessary but NOT sufficient: the MAC
	// frames the workspace id (journal.CheckpointMAC), so the row must
	// also be re-signed. rechainForkedJournal does that, and it runs
	// immediately after RemapIDs for that reason.
	"journal_chain_checkpoints": {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},
	// issue_counters.crew_id (#2034/#1797) is the same gap in the opposite
	// direction: a PRE-#1797 bundle's issue_counters rows still carry
	// crew_id, but on a post-#1797 TARGET that column does not exist in the
	// schema at all — introspectForeignKeys queries the target, sees no
	// issue_counters.crew_id column and so no edge, and pass 2 leaves the
	// bundle row's crew_id pointing at the crew's OLD id while pass 1 just
	// gave that crew a brand-new one.
	//
	// migrateIssueCounterRows (issue_counters_restore.go) then can't find
	// the remapped crew by its NEW id in the bundle's own (already-remapped)
	// crews table, falls back to querying crew_id against the TARGET
	// database, and — on the realistic --as-workspace use case, forking
	// beside the still-present source workspace — finds a crew that really
	// does exist under that old id: the SOURCE crew. The migrated counter
	// then lands under the source's workspace_id instead of the fork's,
	// while RestoreStats.IssueCountersMigrated reports success.
	//
	// Declaring the edge here (used only when the target's real schema does
	// not already declare crew_id, i.e. only for a post-#1797 target — see
	// the "declared" skip in RemapIDs below) makes pass 2 rewrite crew_id
	// alongside every other FK, so migrateIssueCounterRows resolves the row
	// through the bundle's own remapped crews table like everything else.
	"issue_counters": {{column: "crew_id", refTable: "crews", refColumn: "id"}},

	// Bare TEXT workspace_id (#5575). (chat_proposal_operations has the same
	// shape but remapChatProposals already rewrites it.) Each of these tables is in
	// BackupTables and owns its rows by workspace_id, but the schema never
	// declared the FK. Pass 1 gave every row a new id and pass 2 left
	// workspace_id alone, so a fork INSERTed brand-new rows into the SOURCE
	// workspace: the source grew a duplicate notification channel (or a
	// second live automation) and the fork got none.
	"automations":             {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},
	"notification_channels":   {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},
	"user_notification_prefs": {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},
	"pipeline_tags":           {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},
	"run_tags":                {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},
	"routine_step_overrides":  {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},
	// credential_id is a bare TEXT reference too (no FK, so a routines-only
	// bundle restores without credentials): a fork binds the approval to the
	// fork's copy of the credential, or, if it has none, to nothing.
	// The crew is part of what was approved: a fork binds it to its own copy.
	"routine_version_approvals": {
		{column: "workspace_id", refTable: "workspaces", refColumn: "id"},
		{column: "author_crew_id", refTable: "crews", refColumn: "id"},
	},
	"routine_http_credential_approvals": {
		{column: "workspace_id", refTable: "workspaces", refColumn: "id"},
		{column: "credential_id", refTable: "credentials", refColumn: "id"},
	},

	// skills.workspace_id (20261217183356) names the owning workspace with no
	// FK on purpose (see that migration). A fork onto another instance must
	// own its copy. On the same instance the row keeps its id (skills are in
	// nonRemappablePKTables), the source row wins the insert, and
	// database.ReconcileRestoredSkillOwners takes it off the fork's agents.
	"skills": {{column: "workspace_id", refTable: "workspaces", refColumn: "id"}},

	// agent_mcp_bindings.mcp_server_id is polymorphic: mcp_server_scope says
	// whether it names a workspace_mcp_servers or a crew_mcp_servers row, and
	// a trigger (not an FK) validates it. Both edges are listed; pass 2
	// rewrites a value only when it is a key of that table's id map, and ids
	// are instance-unique, so exactly one edge can ever match. Without this the
	// forked agent kept the SOURCE server id and integration resolve in the
	// fork no longer saw its workspace integration (#5575).
	"agent_mcp_bindings": {
		{column: "mcp_server_id", refTable: "workspace_mcp_servers", refColumn: "id"},
		{column: "mcp_server_id", refTable: "crew_mcp_servers", refColumn: "id"},
	},
	// Polymorphic agent-or-user columns (assignee_type, author_type,
	// actor_type). Users are in nonRemappablePKTables, so a user id has no
	// id-map entry and only an agent value is rewritten. A recurring issue or
	// triage rule left naming the SOURCE agent would keep filing work in the
	// fork assigned to an agent of another workspace.
	"missions": {
		{column: "assignee_id", refTable: "agents", refColumn: "id"},
		{column: "author_agent_id", refTable: "agents", refColumn: "id"},
		{column: "planning_assignment_id", refTable: "assignments", refColumn: "id"},
	},
	"recurring_issues": {{column: "assignee_id", refTable: "agents", refColumn: "id"}},
	"triage_rules":     {{column: "assignee_id", refTable: "agents", refColumn: "id"}},
	"mission_comments": {{column: "author_id", refTable: "agents", refColumn: "id"}},
	"mission_activity": {{column: "actor_id", refTable: "agents", refColumn: "id"}},
	// Who handed a round over, from where. Empty for a round a person started.
	"issue_executions": {
		{column: "delegated_by_agent_id", refTable: "agents", refColumn: "id"},
		{column: "delegated_chat_id", refTable: "chats", refColumn: "id"},
		{column: "delegated_parent_id", refTable: "assignments", refColumn: "id"},
	},
	"mission_tasks":    {{column: "completion_assignment_id", refTable: "assignments", refColumn: "id"}},
	"assignments":      {{column: "author_agent_id", refTable: "agents", refColumn: "id"}},
	"projects":         {{column: "lead_id", refTable: "agents", refColumn: "id"}},
	// budget_limits.scope_id names a workspace, crew, mission or agent by
	// scope_kind. A fork's crew or agent budget that still named the source
	// row capped nothing in the fork.
	"budget_limits": {
		{column: "scope_id", refTable: "workspaces", refColumn: "id"},
		{column: "scope_id", refTable: "crews", refColumn: "id"},
		{column: "scope_id", refTable: "missions", refColumn: "id"},
		{column: "scope_id", refTable: "agents", refColumn: "id"},
	},
	// Bare TEXT single-target references added by later migrations.
	"agents":             {{column: "parent_lead_id", refTable: "agents", refColumn: "id"}},
	"credentials":        {{column: "keeper_crew_id", refTable: "crews", refColumn: "id"}},
	"pipeline_schedules": {{column: "wake_pipeline_id", refTable: "pipelines", refColumn: "id"}},
	"composio_settings":  {{column: "managed_credential_id", refTable: "credentials", refColumn: "id"}, {column: "default_mcp_server_id", refTable: "workspace_mcp_servers", refColumn: "id"}},
	"page_panel_alerts":  {{column: "crew_id", refTable: "crews", refColumn: "id"}},
	// journal_entries crew_id / agent_id / mission_id became plain TEXT in
	// v167 so deleting a crew cannot cascade away its audit trail. That is a
	// reason to leave a value naming a row the bundle does NOT carry, which
	// pass 2 already does (no id-map entry). It is not a reason to leave a
	// fork's entry naming the SOURCE's live agent. rechainForkedJournal
	// re-signs every forked row after RemapIDs, so rewriting hashed columns
	// here is safe. span_id names a mission_activity row when it names
	// anything the bundle owns.
	"journal_entries": {
		{column: "crew_id", refTable: "crews", refColumn: "id"},
		{column: "agent_id", refTable: "agents", refColumn: "id"},
		{column: "mission_id", refTable: "missions", refColumn: "id"},
		{column: "span_id", refTable: "mission_activity", refColumn: "id"},
		{column: "actor_id", refTable: "agents", refColumn: "id"},
	},
}

// forkRegeneratedColumns names columns a forked restore must give a NEW value
// to because they carry an identity that is UNIQUE across the whole INSTANCE,
// beyond the row's own primary key.
//
// Pass 1 regenerating `id` is what lets a fork land beside its source, and for
// most tables that is the entire identity. It is not for a table that carries a
// SECOND unique column: the source row is still sitting on the same instance
// holding that value. RestoreDump inserts with INSERT OR IGNORE — deliberately,
// so re-restoring a bundle is idempotent — so the forked row does not fail
// loudly on the collision, it is dropped in silence. Every child row whose FK
// pass 2 correctly rewrote to the fork's brand-new parent id then dangles, and
// the deferred foreign_key_check blames the CHILD for a parent that never
// arrived. That is #2260, where a single missions row took every
// mission_activity row down with it and made --as-workspace unusable for any
// workspace that had ever run a mission.
//
// Membership test, and it is the whole test: is the column unique per INSTANCE?
// A column that is UNIQUE per workspace or per crew needs nothing here —
// crews.slug, missions.identifier and pages.slug are all scoped by a column
// that pass 2 already remaps, so the fork's rows land in a namespace of their
// own. Only a bare `UNIQUE` with no scope column in the key belongs in this
// map.
//
// Regenerating a value is only safe while nothing else stores it. Before adding
// an entry, check that no other table references the column BY VALUE — a
// regenerated token that some sibling row still quotes is worse than the
// collision it fixes. missions.trace_id passes: it is read back on the mission
// row itself (missions_internal.go) and handed to the progress writer for live
// SSE fan-out, and the trace_id that journal_entries and eval_runs carry is an
// agent RUN id (journal/runs.go groups runs by it), never a mission's.
var forkRegeneratedColumns = map[string][]forkRegeneratedColumn{
	"chat_entity_refs": {{column: "event_id", regenerate: func(string) string { return newRemapCUID() }}},
	// Public card identity is not the callback capability. Both are independent
	// on a fork; remapWaitpointSources handles the token PK and Inbox edges.
	"pipeline_waitpoints": {{column: "chat_source_id", regenerate: func(string) string { return "wpc_" + rand.Text() }}},
	// missions.trace_id is `TEXT NOT NULL UNIQUE` with no workspace in the
	// key (migrate_consts_v02_v15.go). Its sibling `identifier` is NOT here:
	// #1733 rescoped that one to UNIQUE(workspace_id, identifier), which is
	// exactly the shape that needs no fork handling.
	"missions": {{column: "trace_id", regenerate: newMissionTraceID}},
}

// forkRegeneratedColumn is one such column and the mint that replaces it. The
// mint takes the OLD value so it can preserve whatever the value's shape says
// about the row — see newMissionTraceID.
type forkRegeneratedColumn struct {
	column     string
	regenerate func(old string) string
}

// missionTracePrefixRe matches the short lowercase tag the mission-creating
// paths put in front of a trace id's random tail: `mission-` from the mission
// and task-state creators, `issue-` from the two issue creators, `tr_` from
// cartographer.Fork. Matching the prefix rather than enumerating the known
// tags means a fifth creator with a fifth tag needs no change here.
var missionTracePrefixRe = regexp.MustCompile(`^[a-z]{1,12}[-_]`)

// defaultMissionTracePrefix is what a regenerated trace id gets when the
// bundle's value carries no recognisable prefix — an old row, or one written
// by something outside the current mint sites. `mission-` is the shape
// internal/api mints for a mission created through the API.
const defaultMissionTracePrefix = "mission-"

// newMissionTraceID mints a replacement for a forked mission's trace_id,
// keeping the source value's prefix so the fork's traces still say how the
// mission was created, and swapping the identifying tail for a fresh CUID —
// the same `<tag> + generateCUID()` shape internal/api writes.
func newMissionTraceID(old string) string {
	prefix := defaultMissionTracePrefix
	if p := missionTracePrefixRe.FindString(old); p != "" {
		prefix = p
	}
	return prefix + newRemapCUID()
}

// foreignKeyEdge captures one FK column's destination.
type foreignKeyEdge struct {
	column    string // column on the source table
	refTable  string // table the FK references
	refColumn string // column on that table (typically "id")
}

// introspectForeignKeys asks SQLite for the FK edges of each table we
// care about. Used exclusively by RemapIDs so we do not have to
// hard-code the schema here — a future migration that adds a new FK
// will be picked up automatically.
//
// `PRAGMA foreign_key_list(<name>)` cannot be parametrised by the SQL
// driver (PRAGMA names are not bindable placeholders), so the table
// identifier is concatenated into the query string. Gate that with
// sqlIdentifierRe so a future caller that forwards external input can
// only inject through a name shaped like a real identifier; the
// regex denies anything containing whitespace, quotes, semicolons,
// or parentheses.
func introspectForeignKeys(ctx context.Context, db *sql.DB, table string) ([]foreignKeyEdge, error) {
	if !sqlIdentifierRe.MatchString(table) {
		return nil, fmt.Errorf("backup: invalid table identifier %q", table)
	}
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_list(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("backup: foreign_key_list(%s): %w", table, err)
	}
	defer rows.Close()
	var out []foreignKeyEdge
	for rows.Next() {
		var (
			id, seq                  int
			refTable, from, to       string
			onUpdate, onDelete, mtch string
		)
		if err := rows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &mtch); err != nil {
			return nil, err
		}
		if from == "" || refTable == "" {
			continue
		}
		if to == "" {
			// Some schemas omit the target column name; SQLite treats it
			// as the referenced table's PK. "id" is our universal PK.
			to = "id"
		}
		out = append(out, foreignKeyEdge{column: from, refTable: refTable, refColumn: to})
	}
	return out, rows.Err()
}

// RemapIDs rewrites every primary-key value in dump and threads the
// mapping through every FK column so the resulting dump can be
// INSERT'd into a database that already contains the source rows
// without a collision. Called only when the admin supplied
// --as-workspace / --as-crew to signal "I want a NEW workspace or
// crew alongside the existing ones".
//
// Scope:
//   - PKs: regenerate the "id" column on every row in BackupTables.
//     Tables that lack an id column (none in the current MVP schema
//     but safe to tolerate) pass through unchanged.
//   - FKs: rewrite any column whose SQLite foreign_key_list, or
//     virtualForeignKeys, names a table we have already remapped. Unknown FK targets are left
//     alone so a row referencing users.id (we do not remap users)
//     still points at the original user.
//
// Introspection runs on the TARGET database so we get the real live
// schema, not whatever the bundle's origin might have had. A table
// missing on the target is treated as "no FKs" and the remap for
// that table is a no-op (RestoreDump later skips the insert too).
func RemapIDs(ctx context.Context, db *sql.DB, dump *DBDump) error {
	if dump == nil {
		return nil
	}
	if err := validateChatDocuments(dump); err != nil {
		return err
	}
	if err := validateWaitpointIdentities(dump); err != nil {
		return err
	}
	if err := rejectMooringCollaborationRemap(dump); err != nil {
		return err
	}
	// table → edges. Build once so the two-pass walk stays fast.
	fks := map[string][]foreignKeyEdge{}
	for _, table := range BackupTables {
		edges, err := introspectForeignKeys(ctx, db, table)
		if err != nil {
			return err
		}
		// Union in the columns the schema does not declare (see
		// virtualForeignKeys), skipping any the target's schema has
		// since grown a real REFERENCES clause for — a future
		// migration that adds the FK must not produce a duplicate
		// edge here.
		// Compare against the schema's own edges only: a polymorphic
		// column (agent_mcp_bindings.mcp_server_id) lists one virtual
		// edge per target table, and the first must not hide the second.
		schemaEdges := edges
		for _, v := range virtualForeignKeys[table] {
			declared := false
			for _, e := range schemaEdges {
				if e.column == v.column {
					declared = true
					break
				}
			}
			if !declared {
				edges = append(edges, v)
			}
		}
		fks[table] = edges
	}

	// Pass 1: regenerate PKs. Walk in BackupTables order so the
	// mapping for a parent table is populated before any child sees
	// its FK rewritten in pass 2.
	//
	// Tables in nonRemappablePKTables are SKIPPED — their IDs are
	// globally namespaced and protected by UNIQUE constraints on
	// human-readable columns (skills.name/.slug, users.email). The
	// target instance already has rows with these IDs (bundled skills
	// from SeedBundledSkills on every boot; admin users from prior
	// installs); regenerating PKs in the dump then INSERT OR IGNORE
	// would collide on the UNIQUE constraint, swallow the bundle row,
	// and leave dependent FK rows (agent_skills.skill_id,
	// crew_members.user_id, chats.created_by) pointing at the new id
	// — which never landed. The cascade aborts the whole restore on
	// the deferred FK check. Skipping these tables means dependent
	// FKs pass through unchanged in pass 2 (no idMap entry), and the
	// target's stable row satisfies the FK at restore time.
	idMap := map[string]map[string]string{}
	for _, table := range BackupTables {
		if nonRemappablePKTables[table] {
			continue
		}
		rows := dump.Tables[table]
		if len(rows) == 0 {
			continue
		}
		for _, row := range rows {
			// Non-PK unique identity, re-minted before the `id` rewrite
			// below and deliberately ahead of its `continue`: a row the
			// bundle carries with no id is inserted verbatim, so it
			// collides on an instance-unique column just as readily as
			// one that gets a new PK. See forkRegeneratedColumns for the
			// failure mode this prevents.
			for _, rc := range forkRegeneratedColumns[table] {
				oldVal, ok := row[rc.column].(string)
				if !ok || oldVal == "" {
					continue
				}
				row[rc.column] = rc.regenerate(oldVal)
			}
			// These IDs identify history or authored dataset keys within the
			// remapped workspace/Page. Reminting them breaks receipt digests,
			// checkpoints or HTML data-row bindings; anchor FKs still remap.
			if table == "document_receipts" || table == "document_checkpoints" || table == "document_comments" || table == "document_proposals" || table == "artifact_data_documents" || table == "artifact_data_runs" {
				continue
			}
			oldID, ok := row["id"].(string)
			if !ok || oldID == "" {
				continue
			}
			newID := newRemapCUID()
			if table == "craft_native_proposals" {
				// Proposal routes and clients require ncp_<24 lowercase hex>.
				// A generic CUID would leave a restored candidate unreachable.
				var random [12]byte
				if _, err := rand.Read(random[:]); err != nil {
					return fmt.Errorf("backup: remint native proposal: %w", err)
				}
				newID = "ncp_" + hex.EncodeToString(random[:])
			}
			if idMap[table] == nil {
				idMap[table] = map[string]string{}
			}
			idMap[table][oldID] = newID
			row["id"] = newID
		}
	}

	// A demo sample reserves a unique approval ID before the gate persists
	// an approval. A fork needs a fresh reservation even in that interval.
	for _, row := range dump.Tables["demo_release_samples"] {
		if old, ok := row["approval_id"].(string); ok && old != "" {
			replacement := idMap["approvals_queue"][old]
			if replacement == "" {
				replacement = "ap_demo_" + newRemapCUID()
			}
			row["approval_id"] = replacement
		}
	}

	// Pass 2: rewrite FK columns via idMap. An FK that points at a
	// table we did not remap (e.g. users) keeps its old value.
	for _, table := range BackupTables {
		rows := dump.Tables[table]
		if len(rows) == 0 {
			continue
		}
		edges := fks[table]
		if len(edges) == 0 {
			continue
		}
		for _, row := range rows {
			for _, edge := range edges {
				oldVal, ok := row[edge.column].(string)
				if !ok || oldVal == "" {
					continue
				}
				if submap, ok := idMap[edge.refTable]; ok {
					if newVal, ok := submap[oldVal]; ok {
						row[edge.column] = newVal
					}
				}
			}
		}
	}
	// Replay actor_id is a typed soft reference to the author of the version.
	for _, row := range dump.Tables["craft_version_ops"] {
		actor, _ := row["actor_id"].(string)
		switch row["actor_kind"] {
		case "agent":
			if next := idMap["agents"][actor]; next != "" {
				row["actor_id"] = next
			}
		case "human":
			if next := idMap["users"][actor]; next != "" {
				row["actor_id"] = next
			}
		}
	}
	// The profile's primary key is page_id, so the generic id map has no
	// craft_native_documents entry. Follow its Page anchor explicitly.
	for _, table := range []string{"craft_native_proposals", "craft_workbook_migrations", "crew_shared_documents"} {
		for _, row := range dump.Tables[table] {
			if old, ok := row["page_id"].(string); ok {
				if mapped := idMap["pages"][old]; mapped != "" {
					row["page_id"] = mapped
				}
			}
		}
	}
	// Composite document FKs point at documents(workspace_id,page_id), not
	// a remapped documents.id. Follow the anchor identities explicitly.
	for _, table := range []string{"document_updates", "document_receipts", "document_checkpoints", "document_comments", "document_proposals", "document_creations"} {
		for _, row := range dump.Tables[table] {
			for column, anchor := range map[string]string{"workspace_id": "workspaces", "page_id": "pages"} {
				if old, ok := row[column].(string); ok {
					if mapped := idMap[anchor][old]; mapped != "" {
						row[column] = mapped
					}
				}
			}
		}
	}
	remapGridCraft(dump, idMap)
	// Dataset keys and live Design state belong to a Page. Rewrite their
	// composite anchors, which reference heads rather than pages; authored node
	// IDs and opaque Yjs bytes remain unchanged.
	for _, table := range []string{"artifact_data_collections", "artifact_data_documents", "artifact_entry_photos", "artifact_entry_proposals", "artifact_entry_approved", "artifact_entry_approved_photos", "artifact_data_runs", "artifact_design_documents"} {
		for _, row := range dump.Tables[table] {
			for column, anchor := range map[string]string{"workspace_id": "workspaces", "page_id": "pages"} {
				if old, ok := row[column].(string); ok {
					if mapped := idMap[anchor][old]; mapped != "" {
						row[column] = mapped
					}
				}
			}
		}
	}
	// Library publications and pins anchor on heads, and a pin names its
	// library by Page id without a foreign key so the copy outlives it.
	for _, table := range []string{"artifact_library_publications", "artifact_library_pins", "artifact_library_pin_files"} {
		for _, row := range dump.Tables[table] {
			for column, anchor := range map[string]string{"workspace_id": "workspaces", "page_id": "pages", "library_page_id": "pages"} {
				if old, ok := row[column].(string); ok {
					if mapped := idMap[anchor][old]; mapped != "" {
						row[column] = mapped
					}
				}
			}
		}
	}
	// Attached files are keyed by Page; the source ids are soft references.
	for _, table := range []string{"artifact_file_blobs", "artifact_version_files"} {
		for _, row := range dump.Tables[table] {
			for column, anchor := range map[string]string{"workspace_id": "workspaces", "page_id": "pages", "source_crew_id": "crews", "source_user_id": "users"} {
				if old, ok := row[column].(string); ok {
					if mapped := idMap[anchor][old]; mapped != "" {
						row[column] = mapped
					}
				}
			}
		}
	}
	if err := remapSlides(dump, idMap); err != nil {
		return err
	}
	dump.chatTranscriptRemap = idMap
	for source, chat := range dump.AgentChatTranscripts {
		if mapped := idMap["chats"][chat]; mapped != "" {
			dump.AgentChatTranscripts[source] = mapped
		}
	}
	if err := remapConversationMetadata(dump, idMap); err != nil {
		return err
	}
	if err := remapWaitpointSources(dump, idMap); err != nil {
		return err
	}
	if err := remapApprovalSources(dump, idMap); err != nil {
		return err
	}
	dropForkedVouching(dump)
	remapDocumentCreationRuns(dump)
	remapChatEntityHistory(dump, idMap)
	remapChatAttachmentKeys(dump, idMap)
	// After the attachment keys: a crew file key in a chat's attachments
	// folder follows the directory renames that pass records.
	remapCrewFileKeys(dump, idMap)
	if err := remapChatProposals(dump, idMap); err != nil {
		return err
	}
	return validateChatDocuments(dump)
}
