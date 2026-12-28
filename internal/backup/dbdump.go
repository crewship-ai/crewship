package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/skills"
)

// copyRestoreRow returns a writable shallow copy even for a nil source.
func copyRestoreRow(row map[string]any) map[string]any {
	dst := make(map[string]any, len(row))
	maps.Copy(dst, row)
	return dst
}

// BackupTables is the ordered list of tables exported in workspace /
// crew scope bundles. The order matters for restore — children are
// inserted after their parents so FK constraints hold (`users` and
// `skills` before the bridge rows that reference them).
//
// What this list deliberately INCLUDES that an earlier draft did not:
//
//   - `users`: previously excluded as "per-instance identity," but
//     crew_members.user_id and chats.created_by both FK into it. On
//     a fresh restore target every crew_members row aborted with a
//     deferred FK violation — the canonical disaster-recovery scenario.
//     Workspace-scope filter narrows users to only those referenced by
//     workspace data (no cross-workspace identity leak). Only who
//     they are is written, never how they sign in (see export_columns.go),
//     and a restore creates them suspended (see restored_people.go).
//   - `skills`: a workspace carries its own skills and the visible
//     ones its agents hold. A crew carries only visible assigned skills.
//   - `chats`: previously listed under the wrong name (`agent_chats`,
//     which is not an actual table). Production code reads from `chats`.
//   - `agent_mcp_bindings`: previously listed as `mcp_bindings`. Same
//     class of name-mismatch silent-skip. Credential-bound bindings
//     will FK-fail on a fresh target because `credentials` is a
//     separate instance-scope concern; that gap is tracked separately.
//   - `journal_entries`: the crew journal is documented as "canonical
//     source of truth for every observable action in the platform";
//     omitting it from the bundle was real data loss. FTS5 triggers
//     repopulate journal_entries_fts on INSERT so search keeps working
//     post-restore.
//
// Removed (orphan entries the schema never created):
// crew_integrations, memory_backups, workspace_memory, crew_memory.
// Agent memory lives on the per-crew container filesystem (`/output`)
// which is collected by the docker phase, not the DB dump.
//
// Removed 2026-09-15 (#2274), the same orphan shape found again: `hooks`,
// `routines`, `schedules` and `webhooks` were never created by any
// migration — the real tables are `hooks_config`, `pipelines`,
// `pipeline_schedules` / `scheduled_jobs` and `pipeline_webhooks` /
// `page_webhooks`, all of which are listed below. `agent_runs` WAS real
// (v01) but v61 (`drop_agent_runs`) folded it into `journal_entries` and
// dropped it; its `agent_runs_archive` snapshot is a one-off migration
// artefact, classified IntentExcludeOperational in intent.go. Every one of
// the five hit RestoreDump's "unknown tables are skipped" branch on every
// restore — a silent no-op that read like coverage. TestBackupTables_*
// (backup_tables_schema_test.go) now pins both directions: every listed
// name exists in the migrated schema, and every workspace-scoped table in
// the schema is either listed or explicitly excluded with a reason.
//
// Still out of scope for MVP (deliberate, with reasons):
// Workspace membership rows are included below. Their restored web execution
// epochs are advanced atomically; historical receipts never authorize new work.
//
// Still excluded:
//   - credentials, oauth_tokens: handled separately by instance backup
//     (PR 4) and intentionally excluded from workspace bundles.
//   - sessions, audit_logs: operational data that stays with the
//     destination instance.
//   - journal_embeddings, journal_entries_archived: BLOB vector data
//     would corrupt under the current TEXT-only round-trip path
//     (normalizeScan coerces []byte to string). Tracked as a runtime
//     hardening follow-up before they can be safely added.
//
// Tables that may not exist in every schema revision are skipped at
// runtime; the exporter logs the skip so operators can see it.
//
// FK-safe order: parents BEFORE children so INSERT OR IGNORE during
// restore lands cleanly. Entries grouped by FK depth from
// workspaces (the anchor) so a hand-edit doesn't accidentally put a
// child before its parent.
//
// Expansion 2026-05-25: added the credentials family, memory/files,
// chat sub-tables, scheduling, mission/workflow, and discovered
// tables so a workspace bundle round-trips the full user state.
// Previously these were silently dropped from bundles — the
// 96-MB UO-Outlands DR scenario lost every credential on restore.
//
// IntentMap (intent.go) is the source of truth for "is this table
// workspace-scoped and should it ride bundles?" — entries here MUST
// have IntentInclude in BackupTableIntent or restore-time drift
// detection will refuse to wipe under --replace. New migrations
// should update BOTH lists. The CI drift test on real schema
// catches the asymmetry; intent_test.go pins the alignment.
var BackupTables = []string{

	// Depth 0: anchor + global identities (no workspace FK)
	"users",
	"workspaces",
	"skills",
	// Depth 1: direct workspace_id children
	"crews",
	"workspace_artifact_creation_policy",
	"workspace_artifact_creation_crews",
	"environment_revisions",
	"service_runtime_intents",
	"chats",
	"execution_origins",
	"agent_operations",
	"chat_entity_refs",
	"workspace_files",
	"journal_entries",
	// journal_entry_priorities (v166) FKs journal_entries(id), so it must land
	// AFTER its parent. It carries the append-only ledger of operator pin/
	// permanent edits: without it a restored bundle's live `priority` values have
	// no ledger to reconcile against, and VerifyChain reads every historical edit
	// as a silent DB-level flip (i.e. as tampering).
	"journal_entry_priorities",
	// journal_chain_checkpoints (v152): signed mid-chain-delete records. No FK
	// to journal_entries (it stores removed seq/hash JSON, not a row ref) and
	// nothing references it, so it is order-independent; kept beside its sibling
	// for readability. Direct workspace_id → generic workspaceFilterSQL default.
	// Without it a restored chain reads every compacted gap as tampering.
	"journal_chain_checkpoints",
	"workspace_members",
	"access_grants",
	"workspace_invitations",
	"workspace_mcp_servers",
	"backup_destinations",
	"scheduled_jobs",
	"port_exposures",
	"eval_runs",
	"gate_reward_history",
	"memory_health_snapshots",
	"feature_flag_overrides",
	"budget_limits",
	"cost_ledger",
	"hooks_config",
	// automations: user-authored "when this happens, run that" rules. Listed
	// explicitly for the same reason hooks_config is — the table carries a
	// plain workspace_id COLUMN and no FOREIGN KEY into the workspaces chain,
	// so the reverse-FK walk never reaches it. That is precisely the shape
	// that lost data in #1437 and #1444, and it is why the totality guard
	// caught this one before a bundle did.
	"automations",
	"issue_counters",
	"subscriptions",
	"inbox_items",
	// inbox_item_reads (A7): per-user read marker, FK inbox_item_id →
	// inbox_items(id), so it must restore after its parent. No workspace_id
	// column — see the workspaceFilterSQL case below.
	"inbox_item_reads",
	// Outbound notifications (#1412). Both carry a direct workspace_id
	// column (dumped via the generic workspaceFilterSQL default), NOT a
	// workspaces FK — so the FK-walk discovery never surfaced them and
	// they must be listed explicitly here. notification_channels (v133)
	// before user_notification_prefs (v161): prefs.channel_id REFERENCES
	// notification_channels(id), so the parent must restore first.
	// notification_deliveries is intentionally absent — it's the
	// operational delivery log (IntentExcludeOperational), not config.
	"notification_channels",
	"user_notification_prefs",
	// notification_channel_agents (v170) references BOTH notification_channels
	// and agents, so it restores after its channel parent above. agents are
	// dumped earlier in this list.
	"notification_channel_agents",
	// notification_templates references notification_channels(id) on its
	// optional channel_id, so it restores after the channel parent too.
	"notification_templates",
	"recurring_issues",
	"triage_rules",
	"workflow_templates",
	"saved_views",
	"labels",
	"milestones",
	"projects",
	// Project-scoped Guest request routing depends on projects and crews.
	"project_guest_issue_intake",
	"project_files", "project_file_versions", "project_file_blobs",
	"missions",
	"issue_work",
	"issue_executions",
	"crew_templates",
	"credential_folders", // credentials.folder_id → credential_folders, so folders land first (ODCH-VLT-01)
	"credentials",
	// Depth 2: workspace via crews
	"crew_members",
	"crew_file_grants", // FK crews, users; one person's access to one crew file
	"crew_file_events", // FK crews, users; what people did with crew files
	"crew_file_trash",  // FK crews, users; where a trashed crew file came from
	"crew_network_requests",
	"crew_network_request_feedback",
	"agents",
	"chat_issue_proposals",     // after chats, workspaces and agents
	"chat_proposal_operations", // after proposal source
	"crew_connections",
	"crew_mcp_servers",
	"credential_crews",
	// After `credentials` (depth 1) and after `crews`/`agents`, which
	// credential_bindings references for CREW and AGENT scope.
	"credential_bindings",
	"credential_fields",
	"provider_login_pools",
	"provider_login_pool_members",
	// Depth 3+: workspace via agents
	"agent_skills",
	"agent_approval_owners",
	"agent_mcp_bindings",
	"agent_credentials",
	"agent_config_history",
	// Restored tombstones and crew data must keep their slugs reserved.
	"agent_slug_reservations",
	"checkpoints",
	// issue_agent_sessions (§9.2, B1 — #2332) must land here: it FKs into
	// missions and agents (both already dumped above), and "assignments"
	// right below FKs INTO IT (session_id, ON DELETE SET NULL) — the
	// child-before-its-own-parent-arrives shape #2260's fix (remap.go's
	// forkRegeneratedColumns doc) exists to prevent.
	"issue_agent_sessions",
	// agent_session_checkpoints (§9.5, B5 — #2345) FKs into
	// issue_agent_sessions (just above) and workspaces; run_id is
	// deliberately NOT an FK (see the migration's own comment), so its
	// position relative to "assignments" below is unconstrained — placed
	// here, immediately after the table it actually depends on.
	"agent_session_checkpoints",
	"assignments",
	"approvals_queue",
	"demo_release_samples",
	"routine_folders", // pipelines.folder_id → routine_folders, so folders land first (ODCH-RT-01)
	"pipelines",
	"routine_folder_members",        // FK pipeline_id → pipelines, folder_id → routine_folders: after both (ODCH-RT-01)
	"routine_templates",             // saved routine definitions (ODCH-RT-22); FK workspace only
	"routine_test_results",          // latest Test run per definition hash (ODCH-RT-13); FK workspace only
	"access_preset_selections",      // informational choice; after membership and typed resource parents
	"crew_access_preset_selections", // after crew and membership parents
	"pipeline_versions",
	"pipeline_drafts",
	"pipeline_schedules",
	"pipeline_webhooks",
	"pipeline_runs",
	"pipeline_step_executions",
	"pipeline_run_artifacts",
	"pipeline_run_step_outputs", // normalized per-step outputs (v159) — run-detail waterfall; FK run_id
	"routine_step_effects",      // committed routine step writes (#5332) — resume replays them; FK run_id
	"pipeline_routine_state",    // cross-run "since last run" watermarks (v155) — FK pipeline_id
	"pending_runs",              // deferred/debounced triggers — durable queued work
	"pipeline_tags",             // routine-definition discovery tags (v125)
	"pipeline_waitpoints",       // suspended workflow state — durable
	"waitpoint_trust_grants",    // standing "stop asking" grants; FK pipeline_id → pipelines
	"gdpr_actions",              // Art. 15/17 compliance audit trail
	// Credential audit/rotations: depend on credentials being in already
	"credential_audit",
	"credential_rotations",
	// Chat sub-entities
	"chat_branches",
	"message_reactions",
	"agent_user_preferences", // restore tombstones before feedback triggers can recreate candidates
	"message_feedback",
	// Memory / mission sub-entities
	"memory_relations",
	"memory_proposals",
	"memory_versions",
	// Onboarding proposals carry an FK to crews (applied_crew_id), so they
	// must be restored after "crews" above — placing them earlier would fail
	// the restore on a dangling reference rather than at review time.
	"onboarding_proposals",
	"mission_tasks",
	"mission_activity",
	"mission_comments",
	// mission_comment_mentions FKs into missions, mission_comments, agents,
	// assignments (assignment_id AND, since B2, claimed_by_run_id) and
	// mission_activity (event_id, §9.3) — all five are dumped ABOVE this
	// line, which is what makes this position FK-safe. It must stay after
	// "mission_comments" in particular: the parent comment is the row a
	// mention is meaningless without, and PRAGMA foreign_keys is ON during
	// restore. mission_activity is dumped further above too (see its own
	// entry), so event_id's FK is satisfied by the same ordering.
	"mission_comment_mentions",
	"issue_mutation_outbox",
	"mission_labels",
	"mission_proposals",
	"mission_relations",
	// mission_code_links FKs into missions AND credentials (credential_id,
	// ON DELETE SET NULL) — both are dumped above, so this position is
	// FK-safe. Direct workspace_id column, so the generic filter applies.
	"mission_code_links",
	// attachments replaces chat_attachments (dropped in
	// 20260806194500_attachments.sql) and holds every attached file's metadata
	// for all three owner kinds. Its exclusive-arc FKs reach missions (147),
	// mission_comments (193) and chats (87), plus users (82) and agents (152) —
	// every one of them is dumped ABOVE this line, which is what makes this
	// position FK-safe with PRAGMA foreign_keys ON during restore. It cannot sit
	// at depth 1 beside chats, where chat_attachments used to: missions and
	// mission_comments come later, so an issue attachment would fail its FK.
	"attachments",
	"skill_invocations",
	"workflow_states",
	"captain_chats",
	"peer_cards",
	"user_peer_consent",
	// Previously IntentInclude but never wired into the dump (the tail of
	// the "#4 intent→dump wiring" gap). All FK parents appear earlier, so
	// restore order is safe.
	"workspace_conversations",
	"workspace_conversation_direct_pairs",
	"workspace_conversation_members",
	"workspace_conversation_messages",
	"workspace_conversation_agents",
	"workspace_conversation_agent_jobs",
	"workspace_conversation_outbox",
	"workspace_conversation_activity",
	"workspace_conversation_continuations",
	"chat_participants",                 // FK chat_id → chats (scoped below)
	"chat_read_cursors",                 // FK chat_id → chats (scoped below)
	"run_tags",                          // FK run_id → pipeline_runs; has workspace_id
	"routine_step_overrides",            // FK pipeline_id; has workspace_id
	"routine_http_credential_approvals", // FK pipeline_id; has workspace_id
	"routine_version_approvals",         // FK pipeline_id; has workspace_id
	"composio_settings",                 // workspace_id PK
	"keeper_governance_settings",        // workspace_id PK
	"retention_settings",                // (workspace_id, key) PK
	"user_models",                       // has workspace_id
	"user_model_provenance",             // has workspace_id; FK users(id) — dumped after users; no FK on message_id by design

	// Pages. Order is FK-safe and load-bearing: `pages` owns everything
	// below it, `page_panels` must precede `page_panel_data`, and both
	// depend on `crews` and `pipeline_runs` already being restored —
	// page_panels.owner_crew_id and page_panel_data.producer_run_id are
	// real foreign keys, and pages.owner_user_id is ON DELETE RESTRICT.
	"page_folders",    // pages.folder_id → page_folders, so folders land first; FK owner_crew_id → crews
	"page_folder_acl", // FK folder_id → page_folders; nullable set_by_user_id → users
	"pages",
	"chat_attachment_documents",  // durable chat file bindings after both parent rows
	"craft_native_documents",     // immutable native profile, Page/workspace FKs remap on fork
	"craft_native_import_losses", // what a Word import left out, per Page
	"crew_shared_documents",      // a crew's content access to a shared chat file's document
	"craft_native_proposals",     // agent candidates awaiting a human decision; FK craft_native_documents
	"artifact_version_heads",
	"artifact_design_documents",
	"artifact_version_blobs",
	"artifact_versions",
	"artifact_file_blobs",              // FK pages; the bytes ride attachment-blobs/
	"artifact_version_files",           // FK artifact_versions and artifact_file_blobs
	"craft_version_ops",                // durable workbook replay history; FK pages and workspaces
	"craft_version_undos",              // durable Undo results; FK pages, workspaces and users
	"craft_version_signature_breaks",   // stored version signature warnings; FK pages and workspaces
	"craft_workbook_migrations",        // immutable conversion receipt; FK to the native profile and source version/blob
	"artifact_addresses",               // FK workspaces and pages
	"artifact_client_releases",         // FK pages
	"artifact_client_release_drawings", // FK pages
	"artifact_client_recipients",       // FK pages; without link and code (withoutClientLink)
	"artifact_client_answers",          // FK artifact_client_recipients and users
	"artifact_client_messages",         // FK artifact_client_recipients
	"artifact_library_publications",    // FK artifact_version_heads
	"artifact_library_pins",            // FK artifact_version_heads; library_page_id is a soft Page reference
	"artifact_library_pin_files",       // FK artifact_library_pins
	"artifact_data_collections",
	"artifact_data_documents",
	"artifact_entry_photos",          // FK artifact_data_documents and artifact_file_blobs
	"artifact_entry_proposals",       // FK pages, artifact_file_blobs, agents, chats and users
	"artifact_entry_approved",        // FK artifact_data_documents
	"artifact_entry_approved_photos", // FK artifact_entry_approved and artifact_file_blobs
	"artifact_data_runs",
	"artifact_project_comments",
	"artifact_project_comment_tasks",
	"artifact_project_comment_replies",
	"artifact_project_origins",
	"craft_agent_created_documents",
	"documents",
	"gridcraft_heads",
	"gridcraft_revisions",
	"gridcraft_operations",
	"gridcraft_audit",
	"gridcraft_outbox",
	"mooring_documents", // after Pages; owns receipts
	"mooring_receipts",
	"mooring_collab_documents",
	"mooring_collab_tasks",
	"mooring_collab_changes",
	"mooring_collab_operations",
	"mooring_collab_target_versions",
	"mooring_collab_target_effects",
	"mooring_collab_checkpoints",
	"mooring_collab_audit",
	"mooring_collab_artifact_edits",
	"document_creations",
	"slides_heads",
	"slides_revisions",
	"slides_receipts",
	"slides_object_ids",
	"document_updates",
	"document_receipts",
	"document_checkpoints",
	"document_comments",         // FK documents; replies follow their root thread
	"document_proposals",        // FK documents; reviewable agent proposals
	"page_panels",               // FK page_id → pages; FK owner_crew_id → crews
	"page_panel_data",           // FK panel_id → page_panels; FK producer_run_id → pipeline_runs
	"page_versions",             // FK page_id → pages
	"page_rule_authors",         // FK page_id → pages; nullable set_by_user_id → users, set_by_agent_id → agents, target_crew_id → crews
	"page_question_holds",       // FK page_id → pages; historical message_id and chat_id
	"page_project_builds",       // FK page_id → pages; nullable requested_by → users
	"page_project_publications", // Build and Page rows precede immutable publications.
	"page_project_live",
	"page_project_withdrawals",
	"page_project_drafts",    // FK page_id → pages; nullable updated_by → users
	"page_project_revisions", // FK page_id → pages; nullable actor_user_id → users
	"page_grants",            // FK page_id → pages; FK granted_by_user_id → users
	"page_public_tokens",     // FK page_id → pages
	// page_webhooks FKs into page_panels (the one panel a token may write) and
	// users (the human who issued it) — both are dumped above this line, which
	// is what makes this position FK-safe with PRAGMA foreign_keys ON during
	// restore. It must stay after page_panels in particular: the token is bound
	// to the panel ROW, and the FK is ON DELETE CASCADE.
	"page_webhooks",     // FK panel_id → page_panels; FK created_by_user_id → users
	"page_panel_alerts", // FK panel_id → page_panels; FK issue_id → missions
}

// DBDump captures the exported rows from one or more tables. Keys are
// table names; values are arrays of column→value maps. JSON encoding
// of sql.NullString and similar types works out of the box because the
// underlying exporter resolves everything to Go scalar / []byte types.
type DBDump struct {
	// AgentChatTranscripts maps bundle file identities to restored chat IDs.
	// Full structured JSONL lives in the encrypted agent-chats section.
	AgentChatTranscripts map[string]string `json:"agent_chat_transcripts,omitempty"`
	chatTranscriptRemap  map[string]map[string]string
	// transcriptsLeftOut are files of the section that a restore leaves out.
	transcriptsLeftOut map[string]bool
	// chatAttachmentPaths holds, per restored crew id, the /output renames a
	// forked restore owes its output-stored chat attachments.
	chatAttachmentPaths map[string]*ChatAttachmentPaths

	// WorkspaceID is the scope anchor. All rows in Tables either belong
	// to this workspace directly (workspace_id column) or transitively
	// through a parent row.
	WorkspaceID string                      `json:"workspace_id"`
	Tables      map[string][]map[string]any `json:"tables"`

	// CrewID is set by DumpCrew only: the crew a crew-scope dump was cut
	// for. It rides inside the encrypted payload, so unlike the manifest's
	// scope it cannot be changed without the key, and unlike the crews
	// table it survives a custom plan that leaves the agents category out.
	// isCrewJournalExtract decides from it (#5578).
	CrewID string `json:"crew_id,omitempty"`

	// scope is DumpWorkspace's independent completeness derivation (#2009),
	// computed in the dump's own snapshot. Not serialised into the payload:
	// the create path records it in the manifest.
	scope *ScopeReconciliation
}

// tableExists reports whether the given table is present in the current
// schema. Used so the exporter silently skips tables that were added
// in newer migrations we have not yet applied (backward-robust).
func tableExists(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`,
		table,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// tableHasColumn reports whether the given table includes column col.
// Not every table scoping is done via workspace_id — some tables are
// workspace-scoped transitively. We emit a filter when the column is
// present and fall back to a scope-aware query otherwise.
func tableHasColumn(ctx context.Context, tx *sql.Tx, table, col string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// skillDumpFilters derives the skill, assignment and author filters from
// one set of skill IDs. A deleted agent can still have an assignment to a
// skill that now belongs to another workspace. That assignment must not
// bring the skill or its author into the dump.
func skillDumpFilters(workspaceID, crewID string, hasSkillOwners bool) (catalog, assignments, authors dumpScopeFilter) {
	agents := "SELECT a.id FROM agents a JOIN crews c ON c.id = a.crew_id WHERE c.workspace_id = ?"
	scope := workspaceID
	if crewID != "" {
		agents, scope = "SELECT id FROM agents WHERE crew_id = ?", crewID
	} else if hasSkillOwners {
		// The production schema can also have agents without a crew.
		agents = "SELECT id FROM agents WHERE workspace_id = ?"
	}
	assignments = dumpScopeFilter{where: "agent_id IN (" + agents + ")", args: []any{scope}}
	held := "s.id IN (SELECT skill_id FROM agent_skills WHERE " + assignments.where + ")"
	args := []any{scope}
	if hasSkillOwners {
		held += " AND " + skills.VisibleSQL
		args = append(args, skills.VisibleArgs(workspaceID)...)
		if crewID == "" {
			// A workspace also carries its unassigned skills.
			held = "(" + held + ") OR s.workspace_id = ?"
			args = append(args, workspaceID)
		}
	}
	ids := "(SELECT s.id FROM skills s WHERE " + held + ")"
	catalog = dumpScopeFilter{where: "id IN " + ids, args: args}
	authors = dumpScopeFilter{where: "SELECT author_id FROM skills WHERE author_id IS NOT NULL AND id IN " + ids, args: args}
	if hasSkillOwners {
		assignments.where += " AND skill_id IN " + ids
		assignments.args = append(assignments.args, args...)
	}
	return catalog, assignments, authors
}

// workspaceFilterSQL provides the schema-independent filters for parent
// checks. DumpWorkspace probes the skills schema before selecting rows.
func workspaceFilterSQL(table, workspaceID string) (string, []any, bool) {
	return workspaceFilterForSchema(table, workspaceID, false)
}

func workspaceFilterForSchema(table, workspaceID string, hasSkillOwners bool) (string, []any, bool) {
	switch table {
	case "craft_version_ops", "craft_version_undos", "craft_version_signature_breaks":
		// Workbook metadata follows its retained version, including workspace scope.
		return "workspace_id = ? AND EXISTS (SELECT 1 FROM artifact_versions v WHERE v.workspace_id = " + table + ".workspace_id AND v.page_id = " + table + ".page_id AND v.version = " + table + ".version)", []any{workspaceID}, true
	case "artifact_project_comment_replies":
		return "comment_id IN (SELECT id FROM artifact_project_comments WHERE workspace_id=?)", []any{workspaceID}, true
	case "workspaces":
		return "id = ?", []any{workspaceID}, true
	case "users":
		// Users are global. Narrow to only the identities the workspace
		// data actually FKs into so a workspace bundle does NOT leak
		// every other user on a multi-workspace instance. The UNION
		// gathers: crew membership owners, chat authors, and authors
		// of custom skills attached to this workspace's agents.
		// The same skill filter also covers a former member who authored
		// an unassigned skill the workspace still owns.
		// Optional provider-pool creators are appended by DumpWorkspace
		// after probing the live schema, so pre-pool databases retain
		// this user scope rather than failing on an absent table.
		_, _, authors := skillDumpFilters(workspaceID, "", hasSkillOwners)
		return `id IN (
			SELECT user_id FROM crew_members WHERE crew_id IN (SELECT id FROM crews WHERE workspace_id = ?)
			UNION SELECT created_by FROM chats WHERE workspace_id = ? AND created_by IS NOT NULL
			UNION ` + authors.where + ")", append([]any{workspaceID, workspaceID}, authors.args...), true
	case "agents":
		return "crew_id IN (SELECT id FROM crews WHERE workspace_id = ?)", []any{workspaceID}, true
	case "skills":
		catalog, _, _ := skillDumpFilters(workspaceID, "", hasSkillOwners)
		return catalog.where, catalog.args, true
	case "agent_skills":
		_, assignments, _ := skillDumpFilters(workspaceID, "", hasSkillOwners)
		return assignments.where, assignments.args, true
	case "crew_network_request_feedback":
		return `request_id IN (SELECT r.id FROM crew_network_requests r JOIN crews c ON c.id = r.crew_id WHERE c.workspace_id = ?) AND chat_id IN (SELECT id FROM chats WHERE workspace_id = ?)`, []any{workspaceID, workspaceID}, true
	case "crew_members", "service_runtime_intents", "crew_network_requests":
		return "crew_id IN (SELECT id FROM crews WHERE workspace_id = ?)", []any{workspaceID}, true
	case "craft_agent_created_documents":
		return "workspace_id = ? AND state = 'ready'", []any{workspaceID}, true
	case "chat_attachment_documents":
		return "workspace_id = ? AND state = 'ready' AND attachment_id IS NOT NULL", []any{workspaceID}, true
	case "chats":
		// chats has a direct workspace_id column. The explicit case
		// also documents this is the renamed `agent_chats` entry —
		// kept in the switch (not the default) so readers can find it.
		return "workspace_id = ?", []any{workspaceID}, false
	case "agent_mcp_bindings":
		// MCP bindings reference agents directly. The credential_id FK
		// remains a gap (credentials are out of scope for workspace
		// bundles); bindings WITH credential_id will FK-fail on restore
		// against a fresh target. Tracked separately.
		return "agent_id IN (SELECT a.id FROM agents a JOIN crews c ON a.crew_id = c.id WHERE c.workspace_id = ?)", []any{workspaceID}, true
	case "pipeline_run_step_outputs", "pipeline_step_executions", "pipeline_run_artifacts":
		// No workspace_id column — scoped via its run.
		return "run_id IN (SELECT id FROM pipeline_runs WHERE workspace_id = ?)", []any{workspaceID}, true
	case "page_project_withdrawals", "page_project_publications", "page_project_live", "page_project_builds", "page_project_drafts", "page_project_revisions":
		// Scope through the owning page, never the nullable (or cross-workspace) editor.
		return "page_id IN (SELECT id FROM pages WHERE workspace_id = ?)", []any{workspaceID}, true
	case "pipeline_versions":
		// Human/autonomous historical versions have no execution origin. Scope
		// through the owning routine, never the optional admission fence.
		return "pipeline_id IN (SELECT id FROM pipelines WHERE workspace_id = ?)", []any{workspaceID}, true
	case "mission_comments":
		// An optional queued-mention origin must not exclude ordinary comments.
		return "mission_id IN (SELECT id FROM missions WHERE workspace_id = ?)", []any{workspaceID}, true
	case "page_versions", "page_rule_authors":
		// Scoped through the page, not through the author. author_agent_id is
		// NULL for every version a HUMAN saved — which is most of them — and
		// the automatic walk preferred it because agents reach a workspace in
		// one hop while pages take two. A workspace's page history would have
		// backed up containing only the edits its agents made.
		return "page_id IN (SELECT id FROM pages WHERE workspace_id = ?)", []any{workspaceID}, true
	case "page_panel_data", "page_panel_alerts":
		// No workspace_id column, and these two MUST be named here rather than
		// left to DiscoverScopedTables, because the automatic walk gets them
		// wrong in the quietest possible way.
		//
		// Both carry a second, NULLABLE foreign key that reaches a
		// workspace-scoped table in fewer hops than their real parent does:
		// page_panel_data.producer_run_id → pipeline_runs, and
		// page_panel_alerts.issue_id → missions. The walk keeps the SHORTEST
		// path, so it picked those — and a filter on a nullable column omits
		// every row where the column is NULL.
		//
		// That is not an edge case, it is the ordinary one. producer_run_id is
		// NULL for every producer that is not a routine — a script on a cron, a
		// container agent, an inbound webhook, which is most of them — and
		// issue_id is NULL for any lapse on a panel that declares no
		// on_failure. Backing up such a workspace dumped ZERO payload rows, the
		// bundle verified clean, and the restore returned pages reading
		// never_produced: the exact outcome intent.go classifies these tables
		// IntentInclude to prevent.
		//
		// Scoped through the panel, whose FK to page_panels is NOT NULL, and
		// onward through the page. TestScopedFilters_NeverTraverseANullableFK
		// keeps the next such table from repeating it.
		return `panel_id IN (SELECT id FROM page_panels WHERE page_id IN ` +
			`(SELECT id FROM pages WHERE workspace_id = ?))`, []any{workspaceID}, true
	case "workspace_conversation_continuations":
		return "source_conversation_id IN (SELECT id FROM workspace_conversations WHERE workspace_id = ?)", []any{workspaceID}, true
	case "workspace_conversation_activity", "workspace_conversation_members", "workspace_conversation_messages", "workspace_conversation_agents", "workspace_conversation_agent_jobs", "workspace_conversation_outbox":
		return "conversation_id IN (SELECT id FROM workspace_conversations WHERE workspace_id = ?)", []any{workspaceID}, true
	case "chat_entity_refs":
		return "chat_id IN (SELECT id FROM chats WHERE workspace_id = ?) AND operation_id IN (SELECT id FROM agent_operations WHERE workspace_id = ?)", []any{workspaceID, workspaceID}, true
	case "chat_participants", "chat_read_cursors":
		// No workspace_id column — scoped via the chat.
		return "chat_id IN (SELECT id FROM chats WHERE workspace_id = ?)", []any{workspaceID}, true
	case "inbox_item_reads":
		// No workspace_id column — scoped via the inbox item. inbox_item_id
		// is NOT NULL (composite PK, not a nullable hop), same shape as
		// chat_read_cursors above.
		return "inbox_item_id IN (SELECT id FROM inbox_items WHERE workspace_id = ?)", []any{workspaceID}, true
	case "pipeline_routine_state":
		// No workspace_id column — scoped via its routine (pipeline).
		return "pipeline_id IN (SELECT id FROM pipelines WHERE workspace_id = ?)", []any{workspaceID}, true
	case "mission_activity":
		// mission_activity DOES have a workspace_id column now
		// (20260904095700_mission_activity_widen.sql, §9.1, B1 — #2332), so
		// without this case the generic `default` branch below would use it
		// directly — and that column is nullable, backfilled once at
		// migration time from missions.workspace_id, with no constraint
		// that keeps it in sync forever after. Relying on it here would
		// make backup coverage of a whole issue's timeline depend on every
		// present and future writer populating it correctly: a single
		// writer that forgot (or a row from before the backfill ran) would
		// silently vanish from every bundle — the exact "we forgot to back
		// up a new table" failure mode §16.1 exists to catch, just at the
		// column level instead of the table level. mission_id is, and
		// always has been, NOT NULL — the transitive join through missions
		// stays the scoping source of truth for this table regardless of
		// what the denormalized column says.
		return "mission_id IN (SELECT id FROM missions WHERE workspace_id = ?)", []any{workspaceID}, true
	default:
		// Generic case: table has a workspace_id column.
		return "workspace_id = ?", []any{workspaceID}, false
	}
}

// DumpWorkspace exports every table in BackupTables restricted to the
// given workspace. It runs in a single BEGIN IMMEDIATE transaction so
// the snapshot is consistent — concurrent writers cannot slip rows
// between our selects. sql.LevelSerializable is the closest
// database/sql abstraction maps to IMMEDIATE on modernc.org/sqlite,
// but we issue the explicit PRAGMA afterwards to be safe against
// driver changes.
func DumpWorkspace(ctx context.Context, db *sql.DB, workspaceID string) (*DBDump, error) {
	// sql.LevelSerializable maps to BEGIN IMMEDIATE on modernc.org/sqlite,
	// which is what we want: the writer lock is grabbed on the first
	// statement so a concurrent writer cannot slip rows between our
	// probes and selects. We deliberately do NOT set PRAGMA query_only
	// on the tx — that pragma persists on the pooled connection after
	// the tx commits and then breaks subsequent writes on that
	// connection.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("backup: begin dump tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	dump := &DBDump{
		WorkspaceID: workspaceID,
		Tables:      map[string][]map[string]any{},
	}
	// Discover the live FK graph once up front. Each entry in
	// BackupTables that doesn't have a hand-rolled case in
	// workspaceFilterSQL falls through to this map for an
	// automatically-derived scope filter. This is the IntentMap →
	// dump wiring that bug #4 was missing.
	scoped, err := discoverScopedTablesTx(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("backup: discover scoped tables: %w", err)
	}
	scopedByName := make(map[string]ScopedTable, len(scoped))
	for _, st := range scoped {
		scopedByName[st.Name] = st
	}
	// Inter-table dependencies for transitive scoping. If a filter uses
	// a sub-query against another table that doesn't exist in the
	// current schema (e.g. a minimal test DB without agent_skills, or
	// a future schema where one of these gets dropped), the SELECT
	// against the absent table would error. Skip the parent entry in
	// that case — matches the "schema revision skip" pattern the
	// existing tableExists check already implements for the table
	// itself. The map values are the sub-query targets.
	filters := map[string]dumpScopeFilter{}
	hasSkillOwners, err := tableHasColumn(ctx, tx, "skills", "workspace_id")
	if err != nil {
		return nil, err
	}
	scopingDependencies := map[string][]string{
		"users":  {"crew_members", "chats", "agent_skills", "skills"},
		"skills": {"agent_skills"},
	}
	// People last: which of them are needed follows from the other rows.
	for _, table := range peopleLast(BackupTables) {
		exists, err := tableExists(ctx, tx, table)
		if err != nil {
			return nil, fmt.Errorf("backup: probe table %s: %w", table, err)
		}
		if !exists {
			continue
		}
		if deps, ok := scopingDependencies[table]; ok {
			depMissing := false
			for _, dep := range deps {
				depExists, err := tableExists(ctx, tx, dep)
				if err != nil {
					return nil, fmt.Errorf("backup: probe dep %s for %s: %w", dep, table, err)
				}
				if !depExists {
					depMissing = true
					break
				}
			}
			if depMissing {
				continue
			}
		}
		where, args, _ := workspaceFilterForSchema(table, workspaceID, hasSkillOwners)
		if table == "agents" {
			hasWorkspace, err := tableHasColumn(ctx, tx, "agents", "workspace_id")
			if err != nil {
				return nil, err
			}
			if hasWorkspace {
				where = "workspace_id = ?"
				args = []any{workspaceID}
			}
		}
		if table == "users" {
			// Included workspace membership/grants can reference humans with no
			// crew or chat. Probe the optional table for older/minimal schemas.
			hasMembers, err := tableExists(ctx, tx, "workspace_members")
			if err != nil {
				return nil, fmt.Errorf("backup: probe workspace member scope: %w", err)
			}
			if hasMembers {
				where = "(" + where + `) OR id IN (SELECT user_id FROM workspace_members WHERE workspace_id = ?)`
				args = append(args, workspaceID)
			}
			// A feedback author may have left the workspace. Include exactly the
			// authors of the feedback rows in this dump, using the same scope.
			hasFeedback, err := tableExists(ctx, tx, "crew_network_request_feedback")
			if err != nil {
				return nil, fmt.Errorf("backup: probe network feedback authors: %w", err)
			}
			if hasFeedback {
				feedbackScope, feedbackArgs, _ := workspaceFilterSQL("crew_network_request_feedback", workspaceID)
				where = "(" + where + ") OR id IN (SELECT user_id FROM crew_network_request_feedback WHERE " + feedbackScope + ")"
				args = append(args, feedbackArgs...)
			}
			where, args, err = includePresetSelectionUsers(ctx, tx, workspaceID, where, args)
			if err != nil {
				return nil, err
			}
			where, args, err = includeConversationUsers(ctx, tx, workspaceID, where, args)
			if err != nil {
				return nil, err
			}
			hasPoolCreator, err := tableHasColumn(ctx, tx, "provider_login_pools", "created_by")
			if err != nil {
				return nil, fmt.Errorf("backup: probe provider pool creator scope: %w", err)
			}
			if hasPoolCreator {
				where = "(" + where + `) OR id IN (
					SELECT created_by FROM provider_login_pools
					WHERE workspace_id = ? AND created_by IS NOT NULL)`
				args = append(args, workspaceID)
			}
			// A folder's sharing outlives whoever set it (set_by_user_id is
			// audit, ON DELETE SET NULL), so the setter is often referenced
			// by nothing else here — an admin in no crew. Without them the
			// ACL row fails its FK on restore. Probed like the pool creator:
			// databases from before #2533 have no such table.
			hasFolderACL, err := tableExists(ctx, tx, "page_folder_acl")
			if err != nil {
				return nil, fmt.Errorf("backup: probe page folder acl setter scope: %w", err)
			}
			if hasFolderACL {
				where = "(" + where + `) OR id IN (
					SELECT set_by_user_id FROM page_folder_acl
					WHERE folder_id IN (SELECT id FROM page_folders WHERE workspace_id = ?)
					  AND set_by_user_id IS NOT NULL)`
				args = append(args, workspaceID)
			}
			// The same for whoever saved a page version or set a panel rule:
			// both columns are ON DELETE SET NULL and outlive membership.
			for _, ref := range []struct{ table, column string }{
				{"page_versions", "author_user_id"}, {"page_rule_authors", "set_by_user_id"},
			} {
				exists, err := tableHasColumn(ctx, tx, ref.table, ref.column)
				if err != nil {
					return nil, fmt.Errorf("backup: probe %s author scope: %w", ref.table, err)
				}
				if exists {
					where = "(" + where + `) OR id IN (
						SELECT ` + ref.column + ` FROM ` + ref.table + `
						WHERE page_id IN (SELECT id FROM pages WHERE workspace_id = ?)
						  AND ` + ref.column + ` IS NOT NULL)`
					args = append(args, workspaceID)
				}
			}
			if where, args, err = includeReferencedPeople(ctx, tx, dump, where, args); err != nil {
				return nil, err
			}
		}
		if where == "workspace_id = ?" {
			// Confirm column presence. If absent, fall through to the
			// discovery-based filter (transitively-scoped tables).
			hasCol, err := tableHasColumn(ctx, tx, table, "workspace_id")
			if err != nil {
				return nil, fmt.Errorf("backup: probe column on %s: %w", table, err)
			}
			if !hasCol {
				st, ok := scopedByName[table]
				if !ok {
					// Table is in BackupTables but unreachable from
					// workspaces via FK walk — either a hardcoded
					// special case that never got a real
					// workspaceFilterSQL entry, or a schema-skew
					// artifact. Skip rather than dump everything.
					continue
				}
				where, args = st.WorkspaceScopeFilter(workspaceID)
			}
		}
		order, err := dumpRowOrder(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		columns, err := exportColumnList(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		query := fmt.Sprintf("SELECT %s FROM %s WHERE %s%s", columns, table, where, order)
		filters[table] = dumpScopeFilter{where: where, args: args}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("backup: select from %s: %w", table, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("backup: columns of %s: %w", table, err)
		}
		var out []map[string]any
		for rows.Next() {
			raw := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range raw {
				ptrs[i] = &raw[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("backup: scan %s: %w", table, err)
			}
			row := make(map[string]any, len(cols))
			for i, c := range cols {
				row[c] = normalizeDocumentScan(table, c, raw[i])
			}
			out = append(out, withoutClientLink(table, row, false))
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("backup: iterate %s: %w", table, err)
		}
		_ = rows.Close()
		dump.Tables[table] = out
	}
	if dump.scope, err = reconcileWorkspaceScopeTx(ctx, tx, workspaceID, dump, filters); err != nil {
		dump.scope = &ScopeReconciliation{SkipReason: err.Error()}
	}
	if err := addPageQuestionHolds(ctx, tx, workspaceID, dump); err != nil {
		return nil, err
	}
	return normalizeWaitpointIdentities(dump, false), nil
}

// tableRowCounts reduces a DBDump to how many rows each table carries —
// len(dump.Tables[table]) per key. Used both to populate
// Manifest.Contents.TableRowCounts at create time and to re-derive the same
// shape from a bundle's payload at verify/restore time so the two are
// directly comparable (#2009).
func tableRowCounts(dump *DBDump) map[string]int {
	if dump == nil {
		return nil
	}
	out := make(map[string]int, len(dump.Tables))
	for table, rows := range dump.Tables {
		out[table] = len(rows)
	}
	return out
}

// crewDumpTables is every table DumpCrew can select from. DumpCrew refuses a
// filter that is not listed here, so the two cannot drift. A restore uses it
// to recognise a crew extract from the decrypted payload itself instead of
// the unauthenticated manifest (see isCrewJournalExtract, #5578).
var crewDumpTables = map[string]bool{
	"users": true, "workspaces": true, "crews": true, "environment_revisions": true,
	"service_runtime_intents": true, "agents": true, "skills": true, "agent_skills": true,
	"crew_members": true, "chats": true, "agent_mcp_bindings": true, "journal_entries": true,
}

// DumpCrew exports rows for a single crew within its workspace. Useful
// for `--scope=crew` backups which produce same-instance bundles (per
// PRD section 2.3).
func DumpCrew(ctx context.Context, db *sql.DB, crewID string) (*DBDump, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("backup: begin dump tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Resolve ownership in the same snapshot used to select the skills.
	var workspaceID string
	if err := tx.QueryRowContext(ctx,
		`SELECT workspace_id FROM crews WHERE id = ?`, crewID,
	).Scan(&workspaceID); err != nil {
		return nil, fmt.Errorf("backup: resolve crew workspace: %w", err)
	}
	dump := &DBDump{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Tables:      map[string][]map[string]any{},
	}
	// Tables to include for crew scope — subset of workspace, filtered
	// further by crew_id where applicable.
	type filter struct {
		table string
		where string
		args  []any
		// requiresCol, if non-empty, must be present on the target
		// table for the filter to apply. Lets us declare workspace-
		// scoped filters on tables (e.g. skills) that may have been
		// reorganized into a global namespace in newer schemas — the
		// pre-flight column probe matches DumpWorkspace's behavior so
		// crew dumps don't crash on a perfectly-valid global table.
		requiresCol string
	}
	// Mirror the workspace-scope additions: chats / agent_mcp_bindings /
	// journal_entries / users / skills (transitive-via-agent-skills).
	// Same FK-parents-first ordering as BackupTables. crew_integrations,
	// memory_backups, workspace_memory, crew_memory all removed because
	// no migration creates them.
	hasSkillOwners, err := tableHasColumn(ctx, tx, "skills", "workspace_id")
	if err != nil {
		return nil, err
	}
	catalog, assignments, authors := skillDumpFilters(workspaceID, crewID, hasSkillOwners)
	filters := []filter{
		{"workspaces", "id = ?", []any{workspaceID}, ""},
		{"crews", "id = ?", []any{crewID}, ""},
		{"environment_revisions", "crew_id = ?", []any{crewID}, ""},
		{"service_runtime_intents", "crew_id = ?", []any{crewID}, ""},
		{"agents", "crew_id = ?", []any{crewID}, ""},
		{"skills", catalog.where, catalog.args, ""},
		{"agent_skills", assignments.where, assignments.args, ""},
		{"crew_members", "crew_id = ?", []any{crewID}, ""},
		{"chats", "agent_id IN (SELECT id FROM agents WHERE crew_id = ?)", []any{crewID}, ""},
		{"agent_mcp_bindings", "agent_id IN (SELECT id FROM agents WHERE crew_id = ?)", []any{crewID}, ""},
		{"journal_entries", "crew_id = ?", []any{crewID}, ""},
		// People last: which of them are needed follows from the rows above.
		// Nobody from a sibling crew is among them.
		{"users", `id IN (
			SELECT user_id FROM crew_members WHERE crew_id = ?
			UNION SELECT created_by FROM chats WHERE agent_id IN (SELECT id FROM agents WHERE crew_id = ?) AND created_by IS NOT NULL
			UNION ` + authors.where + ")", append([]any{crewID, crewID}, authors.args...), ""},
	}
	for _, f := range filters {
		if !crewDumpTables[f.table] {
			return nil, fmt.Errorf("backup: crew dump table %s is not listed in crewDumpTables", f.table)
		}
		exists, err := tableExists(ctx, tx, f.table)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		if f.requiresCol != "" {
			hasCol, err := tableHasColumn(ctx, tx, f.table, f.requiresCol)
			if err != nil {
				return nil, fmt.Errorf("backup: probe column on %s: %w", f.table, err)
			}
			if !hasCol {
				// Table exists but the scoping column doesn't — the table
				// is shared across the instance (skills became global at
				// some point). Skip silently rather than crash.
				continue
			}
		}
		order, err := dumpRowOrder(ctx, tx, f.table)
		if err != nil {
			return nil, err
		}
		if f.table == "users" {
			if f.where, f.args, err = includeReferencedPeople(ctx, tx, dump, f.where, f.args); err != nil {
				return nil, err
			}
		}
		columns, err := exportColumnList(ctx, tx, f.table)
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx,
			fmt.Sprintf("SELECT %s FROM %s WHERE %s%s", columns, f.table, f.where, order),
			f.args...,
		)
		if err != nil {
			return nil, fmt.Errorf("backup: select from %s: %w", f.table, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		var out []map[string]any
		for rows.Next() {
			raw := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range raw {
				ptrs[i] = &raw[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				return nil, err
			}
			row := make(map[string]any, len(cols))
			for i, c := range cols {
				row[c] = normalizeDocumentScan(f.table, c, raw[i])
			}
			out = append(out, row)
		}
		// Pre-existing bug surfaced by CodeRabbit during PR review:
		// DumpCrew was the only loop here that did NOT check rows.Err()
		// after iteration. A driver error mid-iteration would have
		// silently truncated the dump.
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("backup: iterate %s: %w", f.table, err)
		}
		_ = rows.Close()
		dump.Tables[f.table] = out
	}
	return normalizeWaitpointIdentities(dump, false), nil
}

// normalizeScan converts raw sql.Scan values into JSON-friendly Go
// types. []byte becomes string (SQLite's TEXT is our storage standard),
// everything else passes through. Nil stays nil.
func normalizeScan(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

// tableColumns returns the set of column names present on the given
// target table, cached per-transaction so we probe PRAGMA once per
// table. Used by RestoreDump to reject unknown column names that
// could otherwise smuggle arbitrary SQL through dump.json.
func tableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// tableGeneratedColumns returns the target table's generated columns. PRAGMA
// table_info leaves them out, so tableColumns does not allow them and the
// insert skips them, which is right: SQLite computes them. A dump's SELECT *
// still returns them, so the dropped-column report must not count them as
// values the restore lost.
func tableGeneratedColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_xinfo(?) WHERE hidden IN (2, 3)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// quoteIdent applies SQLite's double-quote identifier escaping so the
// identifier survives restore-time concatenation into SQL. Any embedded
// double quote is doubled per the SQLite spec.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// RestoreDump writes the rows from dump into the target database. It
// uses INSERT OR IGNORE so a restore into an instance that already has
// some of the rows (e.g. workspace row from same-slug re-restore) does
// not blow up; callers that want hard conflict semantics should check
// for collisions before invoking.
//
// Security & schema-skew guarantees:
//   - Unknown tables on the target are skipped (not failed) so a bundle
//     produced by a newer Crewship does not explode on restore against
//     an older install.
//   - Column names from dump.json are whitelisted against the target
//     schema via PRAGMA table_info and double-quoted before being
//     concatenated into the SQL string. An attacker who tampered with
//     dump.json cannot smuggle SQL through column identifiers.
//   - Values are otherwise written as the bundle carries them — a
//     restore re-asserts the bundle's truth. The single exception is
//     credentials.security_level, which is not data but the input to a
//     security control: a level the tier table does not define is
//     written at the strictest tier and reported through
//     RestoreStats.SecurityLevelClamps (#1603). A person's sign-in state is
//     never taken from a bundle either: see restoredPerson.
//
// Rows are inserted in the order recorded in BackupTables so parent
// rows land before children and FK enforcement does not explode on
// crew.workspace_id etc.
// orphanGuardedChildren names the child tables whose parent reference
// may point at a row that legitimately did not land. The first was
// inbox_item_reads, which follows inbox_items, whose
// UNIQUE(kind, source_id) was instance-wide and ate every row on a
// fork (#2274) — before the key was scoped per workspace, that is.
// With the scoping in place inbox_items lands on forks and the guard
// is a no-op there, but it stays: a parent can still be absent from a
// bundle that carries its children (a partial/skewed bundle, a future
// table the generator cannot seed), and a read marker for an item that
// did not land is a shortfall to REPORT, not a reason to abort the
// whole restore on the deferred FK check.
var orphanGuardedChildren = map[string]struct {
	column string // the child's FK column
	parent string // the referenced table, whose PK is `id`
}{
	"inbox_item_reads": {column: "inbox_item_id", parent: "inbox_items"},
	// A client who was erased and invited again has another row for the same
	// address here, so the one of the bundle does not land. An answer of a
	// member has no recipient.
	"artifact_client_answers":  {column: "recipient_id", parent: artifactClientsTable},
	"artifact_client_messages": {column: "recipient_id", parent: artifactClientsTable},
}

func RestoreDump(ctx context.Context, db *sql.DB, dump *DBDump) error {
	_, err := RestoreDumpTx(ctx, db, dump, func(context.Context) error { return nil })
	return err
}

// RestoreStats captures the real outcome of a RestoreDump call so the
// caller can distinguish "bundle was empty" from "every row collided
// with an existing primary key and INSERT OR IGNORE silently dropped
// it" — a restore into the source instance is the usual case of the
// latter and is effectively a no-op today.
type RestoreStats struct {
	notesAdded   int // comments the restore wrote itself (endWork)
	RowsSeen     int // total rows in the bundle (sum of len(Tables[*]))
	RowsInserted int // rows that actually landed (sum of RowsAffected)
	// SecurityLevelClamped is how many credentials rows carried a
	// security_level the tier table does not define and were written at
	// the strictest tier instead. See clampRestoredSecurityLevel.
	SecurityLevelClamped int
	// SecurityLevelClamps is a bounded sample of those rows — enough for
	// an admin to go and re-tier them by hand, capped so a wildly
	// malformed bundle cannot make the restore result unbounded.
	SecurityLevelClamps []SecurityLevelClamp
	// ColumnsDropped counts every value the restore threw away because the
	// target has no such column — one per (row, column), so a column
	// missing on 500 rows counts 500. See dropped_columns.go for why this
	// is counted at all.
	ColumnsDropped int
	// DroppedColumns is the bounded per-(table, column) breakdown of the
	// above, in the order the insert loop met them.
	DroppedColumns []DroppedColumn
	// IssueCountersMigrated counts issue_counters bundle rows this restore
	// translated from the pre-#1797 {crew_id, next_number} shape into the
	// post-#1797 {workspace_id, prefix, next_number} shape by resolving
	// each row's crew (#2034). Two rows whose crews share an effective
	// prefix count as one migrated pair even though only one row lands —
	// see migrateIssueCounterRows. Zero on an ordinary restore, where
	// every issue_counters row already carries the current key.
	IssueCountersMigrated int
	// IssueCountersRowsCollapsed is how many of IssueCountersMigrated's
	// rows were then folded away by that same migration merging two
	// crews' counters onto one (workspace, prefix) row (#2255) —
	// IssueCountersMigrated minus the number of distinct groups actually
	// written. Manifest.Contents.TableRowCounts["issue_counters"] records
	// the bundle's pre-migration row count, so this is exactly how much
	// lower RowsInsertedByTable["issue_counters"] legitimately comes in
	// even on a fully successful restore — see expectedInsertCounts.
	IssueCountersRowsCollapsed int
	// RowsInsertedByTable is RowsInserted broken out per table (#2009) —
	// every table the bundle touched gets an entry, including 0 when
	// every row for that table collided or was dropped. This is what lets
	// a caller compare what actually landed against
	// Manifest.Contents.TableRowCounts table by table, rather than only
	// noticing a shortfall in aggregate the way the RowsSeen/RowsInserted
	// no-op check already does.
	RowsInsertedByTable map[string]int
	// RowsHere counts, per table, bundle rows whose primary key is here already.
	// A row that collided with another one some other way is not among them.
	RowsHere map[string]int
	// UsersCreated is how many bundle users this restore created on the
	// target. A user whose id or email already existed is not counted: it
	// keeps its target row. Every created user is an identity that can sign
	// in on this installation, so a caller reports the number.
	UsersCreated int
	// InstanceRolesDropped is how many of those users carried an instance
	// role in the bundle. A workspace or crew bundle never grants instance
	// authority: the role is written as NULL.
	InstanceRolesDropped int
	// RevokedRowsKept counts, per table, bundle rows that were not restored
	// because the target holds a deleted (revoked) row with the same id
	// (see revocationTombstoneTables), or because they are the membership of
	// a member this instance has removed (see memberRemovalFence).
	RevokedRowsKept map[string]int
	// LinksOfDeletedKeys counts what does not return because its credential
	// was deleted here since the backup. A dry run counts the same.
	LinksOfDeletedKeys int
	// RightsNotRestored counts, per table, the bundle's memberships and grants
	// that were left out (see todaysRights). InvitationsWaiting is how many
	// people were invited instead.
	RightsNotRestored  map[string]int
	InvitationsWaiting int
	// SwitchedOff counts what arrived switched off (see selfStarting).
	SwitchedOff int
	// Changes lists what of the bundle did not come back as it was (askAgain).
	Changes []RestoreChange
	// WorkEnded counts work that was under way and is not continued (endWork).
	WorkEnded int
	// EnvironmentRebuilds names the restored crews (by slug, or id when the
	// slug is empty) whose recorded environment image this restore did not
	// land and the target does not have. Their cached_image and config_hash
	// were cleared, so the next start rebuilds the environment.
	EnvironmentRebuilds []string
}

// RestoreDumpTx is RestoreDump with a caller-supplied preflight hook
// that runs inside the same transaction after all validation but
// before the commit. If the hook returns an error the tx rolls back
// so partial restores do not commit DB state when downstream phases
// (Docker CopyTo, etc.) are about to fail.
//
// Returns RestoreStats so callers can warn the admin when the bundle
// was non-empty but nothing was inserted (the classic "INSERT OR
// IGNORE swallowed every PK collision" scenario that happens when
// you restore into the same instance that produced the bundle).
func RestoreDumpTx(ctx context.Context, db *sql.DB, dump *DBDump, preCommit func(context.Context) error) (RestoreStats, error) {
	return RestoreDumpTxHooks(ctx, db, dump, &RestoreDumpHooks{PreCommit: preCommit})
}

// restoreTargetPreflightsIn runs the checks that decide whether the TARGET
// database may receive dump at all. They only read, and they run before any
// hook or insert, so RestoreDumpTxHooks and a dry run (dryRunRestorePreflight)
// share them: a dry run that skipped them reported success for a restore the
// real run then refused.
//
// keepsArtifacts: a restore that leaves the artifacts of today alone takes
// nothing from an editor that is open on one of them.
func restoreTargetPreflightsIn(ctx context.Context, tx *sql.Tx, dump *DBDump, legacySourceVersions []int, keepsArtifacts bool) error {
	if err := runAdmissionRestorePreflightIn(ctx, tx, dump, legacySourceVersions); err != nil {
		return err
	}
	if err := validatePrivateArtifactContextTarget(ctx, tx, dump); err != nil {
		return err
	}
	if keepsArtifacts {
		return nil
	}
	return rejectMooringDeliveryRestoreTarget(ctx, tx, dump)
}

// dryRunRestorePreflight runs the refusals RestoreDumpTxHooks applies before
// its first write, against db, without writing: the pre-transaction collision
// and input checks, then restoreTargetPreflightsIn inside a read-only
// transaction that is always rolled back. The checks the --replace wipe repeats
// inside PreInsert (ReplaceWorkspaceContentsWithOptions) already ran in
// RestoreBackup before the dry-run branch (rejectPrivateArtifactWorkspaceReplacement
// and runAdmissionBundlePreflight).
func dryRunRestorePreflight(ctx context.Context, db *sql.DB, dump *DBDump, legacySourceVersions []int, keepsArtifacts bool) error {
	if err := rejectMooringCollaborationCollision(ctx, db, dump); err != nil {
		return err
	}
	if err := rejectGridCraftHistoryCollision(ctx, db, dump); err != nil {
		return err
	}
	if err := rejectRunAdmissionInput(dump, false); err != nil {
		return err
	}
	if err := validateChatDocuments(dump); err != nil {
		return err
	}
	if err := validatePrivateArtifactContextDump(dump, legacySourceVersions); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("backup: begin dry-run preflight tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return restoreTargetPreflightsIn(ctx, tx, dump, legacySourceVersions, keepsArtifacts)
}

// RestoreDumpHooks carries optional tx-bound callbacks that run at
// well-defined points inside RestoreDumpTxHooks's transaction. nil
// closures or a nil RestoreDumpHooks are equivalent to no-ops.
type RestoreDumpHooks struct {
	replayRows          map[string][]int64
	credentialRelations []credentialRelationBatch
	// relationsReady: credentialRelations is prepared, also when it is empty.
	relationsReady bool
	// Bundle source versions only strengthen unsupported-transport refusals.
	legacySourceVersions []int
	// memberRemovals keeps members this instance has removed out of the
	// restore (see memberRemovalFence). nil restores every membership row.
	memberRemovals *memberRemovalFence
	// rights leaves the bundle's own memberships and grants out. nil restores
	// them as they are.
	rights *todaysRights
	// keepsArtifacts: the artifacts that are here were taken out of the dump.
	keepsArtifacts bool
	// RejectNoOp refuses a nonempty dump whose rows all collided, before
	// PostInsert/PreCommit can publish filesystem or service changes.
	// The insert transaction rolls back and its statistics remain available.
	RejectNoOp bool
	// PreInsert runs INSIDE the tx, AFTER PRAGMA setup but BEFORE the
	// per-table INSERT pass. Used by --replace mode to wipe the
	// target workspace's rows first so the bundle can land with
	// original IDs intact.
	PreInsert func(ctx context.Context, tx *sql.Tx) error
	// PostInsert runs INSIDE the tx, AFTER the per-table INSERT pass
	// and BEFORE the FK integrity check. Used to write rows that
	// reference what the restore just inserted — the DR provenance row
	// (#1716) FKs into workspaces(id), so it cannot be written before
	// that workspace row exists, and it must be inside the same tx so a
	// rolled back restore cannot leave behind a claim that a workspace
	// came from a bundle whose rows never landed.
	PostInsert func(ctx context.Context, tx *sql.Tx) error
	// PreCommit runs INSIDE the tx, AFTER all INSERTs and the FK
	// integrity check, BEFORE Commit. Used by the docker phase: a
	// CopyTo failure rolls the DB back rather than leaving a
	// half-restored container with orphan rows.
	PreCommit func(ctx context.Context) error
}

// RestoreDumpTxHooks runs the restore INSERTs inside a transaction
// with the supplied lifecycle hooks. See RestoreDumpHooks for the
// contract of each hook.
func RestoreDumpTxHooks(ctx context.Context, db *sql.DB, dump *DBDump, hooks *RestoreDumpHooks) (RestoreStats, error) {
	if err := validateWaitpointIdentities(dump); err != nil {
		return RestoreStats{}, err
	}
	imageUse := resourcelifecycle.Images(db)
	releaseImages := imageUse.Restore()
	defer releaseImages()
	// Restore preserves exact captured selections. Image ownership is not
	// authority to replace an environment with newly resolved dependencies.
	// The one exception is a live crew whose environment this restore did not
	// land and whose image the target lacks: it is marked for a rebuild and
	// reported (RestoreStats.EnvironmentRebuilds) rather than refusing the
	// whole workspace. See markMissingEnvironmentsForRebuild.

	if err := rejectMooringCollaborationCollision(ctx, db, dump); err != nil {
		return RestoreStats{}, err
	}
	if err := rejectGridCraftHistoryCollision(ctx, db, dump); err != nil {
		return RestoreStats{}, err
	}

	if hooks == nil {
		hooks = &RestoreDumpHooks{}
	}
	var restoredImageCrews []string
	insertedCrewImages := map[string]string{}
	// Crews this restore brings back from a target tombstone; their
	// crew-deletion side effects are undone with them (see
	// reviveCrewServiceCredentialsTx).
	var revivedCrews []revivedCrew
	var stats RestoreStats
	if err := rejectRunAdmissionInput(dump, false); err != nil {
		return stats, err
	}
	if err := validateChatDocuments(dump); err != nil {
		return stats, err
	}
	if err := validatePrivateArtifactContextDump(dump, hooks.legacySourceVersions); err != nil {
		return stats, err
	}
	// PRAGMA foreign_keys is a no-op inside an open transaction per
	// the SQLite docs, so we must set it on a held connection BEFORE
	// BeginTx. db.Conn pins us to a single pooled connection; we
	// release it on defer so the pragma setting does not leak to
	// unrelated callers that happen to get this connection next.
	conn, err := db.Conn(ctx)
	if err != nil {
		return stats, fmt.Errorf("backup: acquire conn: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`); err != nil {
		return stats, fmt.Errorf("backup: enable FK enforcement: %w", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return stats, fmt.Errorf("backup: begin restore tx: %w", err)
	}
	if err := rejectMooringCollaborationCollision(ctx, tx, dump); err != nil {
		_ = tx.Rollback()
		return stats, err
	}
	if err := rejectGridCraftHistoryCollision(ctx, tx, dump); err != nil {
		_ = tx.Rollback()
		return stats, err
	}
	// Defer FK checks until commit. Without this, the tombstone purge
	// pass walks tables in BackupTables order (parents first), so
	// deleting a soft-deleted `workspaces` row before its child
	// `crews` rows fires "FOREIGN KEY constraint failed" — even
	// though the bundle is about to re-INSERT both. defer_foreign_keys
	// is per-transaction (vs PRAGMA foreign_keys which is connection-
	// scoped) so it stays scoped to this restore and won't leak to
	// other tx on the same connection.
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
		return stats, fmt.Errorf("backup: defer FK enforcement: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := restoreTargetPreflightsIn(ctx, tx, dump, hooks.legacySourceVersions, hooks.keepsArtifacts); err != nil {
		return stats, err
	}
	if err := withoutErasedClients(ctx, tx, dump); err != nil {
		return stats, err
	}
	checks := hooks.credentialRelations
	if !hooks.relationsReady {
		checks, err = credentialRelationBatches(dump, nil, false)
		if err != nil {
			return stats, err
		}
	}
	if err := checkCredentialRelations(ctx, tx, checks); err != nil {
		return stats, err
	}
	webEpochBefore, err := webAuthorityEpoch(ctx, tx)
	if err != nil {
		return stats, fmt.Errorf("backup: read live web authority epoch: %w", err)
	}
	// PreInsert hook runs BEFORE any per-table INSERT. The canonical
	// use case is --replace: clear the target workspace's rows so the
	// bundle's rows land with their original IDs instead of either
	// colliding (PK clash) or being silently dropped (INSERT OR
	// IGNORE no-op against a fresh-bootstrap row with the same slug).
	if hooks.PreInsert != nil {
		if err := hooks.PreInsert(ctx, tx); err != nil {
			return stats, fmt.Errorf("backup: pre-insert hook: %w", err)
		}
	}
	// After PreInsert: user ids are reconciled to the target's, and a
	// --replace wipe (which leaves workspace_member_removals alone) has run.
	if err := applyMemberRemovalFenceTx(ctx, tx, dump, hooks.memberRemovals, &stats); err != nil {
		return stats, err
	}
	if err := hooks.rights.leaveOut(ctx, tx, dump, &stats); err != nil {
		return stats, err
	}

	if err := checkChatDocumentTargets(ctx, tx, dump, false); err != nil {
		return stats, err
	}
	dump, err = withoutInboxOrigins(dump)
	if err != nil {
		return stats, err
	}
	// Bundle columns the target schema does not have are dropped from the
	// INSERT below. That is deliberate (see RestoreDump's doc comment), but
	// doing it in silence is what made #1437, #1444, #1973 and #2034 quiet
	// data loss instead of a loud failure — dropping the key column of a
	// re-keyed table degenerates the statement into a NOT NULL violation
	// that OR IGNORE then swallows. Counted here, reported to the operator
	// by the caller. See dropped_columns.go.
	if current, err := convertRestoreWaitpoints(ctx, tx); err != nil {
		return stats, err
	} else if current {
		dump = normalizeLegacyWaitpointRestore(dump)
	}
	var dropped droppedColumnTally
	restoredMissions := map[string]bool{}
	entries := restoredEntries{apps: map[string]bool{}, entries: map[[4]string]bool{}}
	present := primaryKeys{}
	hasIssueWork, err := tableExistsTx(ctx, tx, "issue_work")
	if err != nil {
		return stats, fmt.Errorf("backup: probe issue_work: %w", err)
	}
	if err := refuseMissingPeople(ctx, tx, dump); err != nil {
		return stats, err
	}
	legacyRestoreOrigins := map[string]string{}
	type legacyRecoveryRow struct {
		table   string
		row     map[string]any
		allowed map[string]bool
	}
	var legacyRecoveryRows []legacyRecoveryRow
	conversationAssignments := map[string]bool{}
	for _, job := range dump.Tables["workspace_conversation_agent_jobs"] {
		if id, _ := job["assignment_id"].(string); id != "" {
			conversationAssignments[id] = true
		}
	}
	for _, table := range BackupTables {
		rows, ok := dump.Tables[table]
		if !ok || len(rows) == 0 {
			continue
		}
		stats.RowsSeen += len(rows)
		exists, err := tableExistsTx(ctx, tx, table)
		if err != nil {
			return stats, fmt.Errorf("backup: probe %s: %w", table, err)
		}
		if !exists {
			if table == "craft_workbook_migrations" {
				return stats, fmt.Errorf("backup: target schema cannot preserve Sheet conversion history")
			}
			// Target lacks this table — skip rather than failing so a
			// bundle from a newer schema can restore (partially) here.
			continue
		}
		// What stays in the trash is not even tried: a trigger could refuse it.
		if comes := hooks.rights.inTrash().returning(table, rows); len(comes) < len(rows) {
			if stats.RowsHere == nil {
				stats.RowsHere = map[string]int{}
			}
			stats.RowsHere[table] += len(rows) - len(comes) - hooks.rights.inTrash().notHere(table, rows)
			rows = comes
		}
		linked, withDeleted, err := withoutDeletedCredentials(ctx, tx, table, rows, present)
		if err != nil {
			return stats, err
		}
		if withDeleted > 0 {
			if stats.RevokedRowsKept == nil {
				stats.RevokedRowsKept = map[string]int{}
			}
			stats.RevokedRowsKept[table] += withDeleted
		}
		rows = linked
		allowed, err := tableColumns(ctx, tx, table)
		if err != nil {
			return stats, fmt.Errorf("backup: columns of %s: %w", table, err)
		}
		generated, err := tableGeneratedColumns(ctx, tx, table)
		if err != nil {
			return stats, fmt.Errorf("backup: generated columns of %s: %w", table, err)
		}
		// Dropping an admission fence is a security downgrade, not ordinary
		// schema skew: an older target would classify this work as autonomous.
		if !allowed["chat_origin_id"] {
			for _, row := range rows {
				if value, exists := row["chat_origin_id"]; exists && value != nil {
					if text, ok := value.(string); !ok || text != "" {
						return stats, fmt.Errorf("backup: unsupported authority schema: target %s cannot preserve chat_origin_id", table)
					}
				}
			}
		}
		// #2034: a pre-#1797 bundle's issue_counters rows are keyed on
		// crew_id, which a post-#1797 target does not have a column for.
		// Rewrite them into the target's actual key BEFORE the generic
		// column whitelist below ever sees crew_id, so the row lands
		// instead of degenerating into a swallowed NOT NULL violation.
		// Gated on the target actually being post-rekey — an older target
		// still keyed on crew_id needs no translation at all.
		if table == issueCountersTable && allowed["workspace_id"] && allowed["prefix"] && !allowed["crew_id"] {
			migratedRows, n, collapsed, err := migrateIssueCounterRows(ctx, tx, rows, dump.Tables["crews"], dump.Tables["missions"], dump.Tables["workspaces"])
			if err != nil {
				return stats, fmt.Errorf("backup: migrate issue_counters rows: %w", err)
			}
			rows = migratedRows
			stats.IssueCountersMigrated += n
			stats.IssueCountersRowsCollapsed += collapsed
		}
		// Purge tombstones whose primary key collides with a bundle row.
		// Without this, a row that was soft-deleted on the target (the
		// admin removed a crew through the UI; the row stays with
		// deleted_at set) silently shadows the bundle row at INSERT OR
		// IGNORE time, and the whole restore reports zero rows inserted
		// — see the "no-op restore detection" path in runner_restore.go.
		// The semantic: a restore re-asserts the bundle's truth, so a
		// tombstone with the same PK is overwritten on user request.
		//
		// Revocation-bearing tables are the exception: a deleted webhook,
		// credential or invitation on the target is a revocation made after
		// the bundle, and restoring old data never restores revoked
		// authority. Their tombstones stay, the colliding bundle rows are
		// ignored, and the count is reported (see revocationTombstoneTables).
		if allowed["id"] && allowed["deleted_at"] {
			if table == "crews" {
				revived, err := revivedCrewsTx(ctx, tx, rows)
				if err != nil {
					return stats, err
				}
				revivedCrews = revived
			}
			if table == "credentials" {
				if err := reviveCrewServiceCredentialsTx(ctx, tx, rows, revivedCrews); err != nil {
					return stats, err
				}
			}
			if revocationTombstoneTables[table] {
				kept, err := countTargetTombstonesTx(ctx, tx, table, rows)
				if err != nil {
					return stats, err
				}
				if kept > 0 {
					if stats.RevokedRowsKept == nil {
						stats.RevokedRowsKept = map[string]int{}
					}
					stats.RevokedRowsKept[table] += kept
				}
			} else if err := purgeTombstonesTx(ctx, tx, table, rows); err != nil {
				return stats, err
			}
		}
		if table == "chat_entity_refs" {
			rows = orderedChatEntityRefs(rows)
		}
		if column, ok := selfParentColumns[table]; ok && allowed[column] {
			rows = parentFirstRows(rows, column)
		}
		tableInserted := 0
		for _, originalRow := range rows {
			restoreWorkbookAudience := false
			// main's conversation sanitiser runs FIRST: it rebuilds the row
			// from the original, so the held-work override below — which
			// copies whatever row is current — has to come after it or its
			// CANCELLED status would be thrown away.
			row := safeConversationRestoreRow(table, originalRow, conversationAssignments)
			row, err = safeGridCraftRestoreRow(table, row)
			if err != nil {
				return stats, err
			}
			if table == "gridcraft_heads" {
				restoreWorkbookAudience, err = prepareRestoredGridCraftAudience(ctx, tx, row)
				if err != nil {
					return stats, err
				}
				if err = fenceGridCraftTarget(ctx, tx, row["workspace_id"].(string), row["page_id"].(string), false); err != nil {
					return stats, err
				}
				if _, err = tx.ExecContext(ctx, `DELETE FROM gridcraft_intents WHERE workspace_id=? AND page_id=?`, row["workspace_id"], row["page_id"]); err != nil {
					return stats, err
				}
				if _, err = tx.ExecContext(ctx, `DELETE FROM gridcraft_sessions WHERE workspace_id=? AND page_id=?`, row["workspace_id"], row["page_id"]); err != nil {
					return stats, err
				}
				if _, err = tx.ExecContext(ctx, `UPDATE gridcraft_heads SET generation=MAX(generation,?) WHERE workspace_id=? AND page_id=?`, row["generation"], row["workspace_id"], row["page_id"]); err != nil {
					return stats, err
				}
			}
			if table == "hooks_config" {
				copy := copyRestoreRow(row)
				if allowed["host_authorization"] {
					copy["host_authorization"] = ""
				}
				if copy["handler_kind"] == "shell" {
					copy["enabled"] = int64(0)
				}
				row = copy
			}
			row, err = safeDocumentRestoreRow(table, row)
			if err != nil {
				return stats, err
			}
			if table == "documents" {
				if _, err := tx.ExecContext(ctx, `UPDATE documents SET epoch=MAX(epoch+1,?),generation=generation+1,content_generation=content_generation+1,writer='',owner='',lease_until=0 WHERE workspace_id=? AND page_id=?`, row["epoch"], row["workspace_id"], row["page_id"]); err != nil {
					return stats, fmt.Errorf("backup: fence existing document writer: %w", err)
				}
			}
			if err := validateSlidesRestoreRow(table, row); err != nil {
				return stats, err
			}
			// Restoring a held issue must not restart work that was still stopping
			// at backup time. Preserve historical terminal runs and their brief
			// snapshots; import nonterminal held runs as cancelled.
			if table == "assignments" && hasIssueWork {
				status, _ := row["status"].(string)
				if status != "COMPLETED" && status != "FAILED" && status != "CANCELLED" {
					var held bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_work WHERE mode='human' AND (mission_id=? OR mission_id=? OR mission_id=?))`, row["mission_id"], row["chat_id"], row["group_id"]).Scan(&held); err != nil {
						return stats, fmt.Errorf("backup: read held work: %w", err)
					}
					if held {
						copy := copyRestoreRow(row)
						copy["status"], copy["outcome"] = "CANCELLED", "CANCELLED"
						row = copy
					}
				}
			}
			legacySourceRow := row
			row, err = fenceLegacyRestoredWork(ctx, tx, table, row, allowed, legacyRestoreOrigins)
			if err != nil {
				return stats, err
			}
			// pendingClamp is only reported if the row actually lands:
			// INSERT OR IGNORE silently drops a PK collision, and telling an
			// admin to go re-tier a credential this restore never touched
			// would send them after a row that is already correct.
			var pendingClamp *SecurityLevelClamp
			pendingInstanceRoleDrop := false
			addressEarlier := false
			row = withoutClientLink(table, row, true)
			if table == "users" {
				pendingInstanceRoleDrop = row["instance_role"] != nil
				row = restoredPerson(row, time.Now())
			}
			if table == pagePublicTokensTable {
				row = endedPageLink(row, time.Now())
			}
			if table == artifactAddressesTable {
				if addressEarlier, err = makeRoomForArtifactAddress(ctx, tx, row); err != nil {
					return stats, err
				}
			}
			if row = entries.prepare(table, row, allowed); row == nil {
				continue
			}
			cols := make([]string, 0, len(row))
			placeholders := make([]string, 0, len(row))
			args := make([]any, 0, len(row))
			keys := make([]string, 0, len(row))
			for k := range row {
				keys = append(keys, k)
			}
			sortStrings(keys)
			tallyDroppedColumns(&dropped, table, keys, allowed, generated)
			for _, k := range keys {
				// Sequence is an installation-local scan position, not event identity.
				// Let SQLite allocate it so imports cannot collide with another tenant.
				if table == "chat_entity_refs" && k == "chat_seq" {
					continue
				}
				if !allowed[k] {
					continue
				}
				val := row[k]
				if addressEarlier && k == "is_current" {
					val = 0
				}
				// Bundle data cannot authorize callbacks on the destination.
				if table == "pipeline_waitpoints" && k == "callback_token_hash" {
					val = nil
				}
				if documentBinaryColumn(table, k) {
					// Early native-proposal bundles encoded this BLOB as TEXT.
					// Preserve readable legacy candidates without weakening the
					// strict tagged encoding of any other document column.
					if table == "craft_native_proposals" && k == "content" {
						if legacy, ok := val.(string); ok {
							val = []byte(legacy)
						}
					}
					val, err = restoreDocumentBinary(val)
					if err != nil {
						return stats, fmt.Errorf("backup: %s.%s: %w", table, k, err)
					}
				}
				// The one VALUE-level check in this loop, and it is
				// deliberately here rather than in the PreInsert hook:
				// PreInsert is composed by the caller (runner_restore.go),
				// so a guard placed there would protect the runner's restore
				// and miss RestoreDump / RestoreDumpTx and every other
				// caller. security_level feeds a security control, not a
				// user's data — the guarantee has to hold for every path
				// into the column, so it sits on the insert itself.
				// Reasoning in full: security_level.go.
				//
				// row is the caller's dump and is never mutated; only the
				// bound argument changes.
				if table == credentialsTable && k == securityLevelColumn {
					fixed, clamped := clampRestoredSecurityLevel(val)
					if clamped {
						c := newSecurityLevelClamp(row, val)
						pendingClamp = &c
					}
					val = fixed
				}
				// #5045: approved hosts are a delivery precondition; see
				// normalizeRestoredAllowedHosts.
				if table == credentialsTable && k == allowedHostsColumn {
					val = normalizeRestoredAllowedHosts(val)
				}
				// #5045: a skill lock is an instance administrator's
				// decision over a row every workspace shares, so a
				// workspace bundle never brings one back.
				if table == "skills" {
					switch k {
					case "locked":
						val = 0
					case "locked_by", "locked_at":
						val = nil
					}
				}
				cols = append(cols, quoteIdent(k))
				placeholders = append(placeholders, "?")
				args = append(args, val)
			}
			if len(cols) == 0 {
				continue
			}

			// A mission insert creates its default work row. Replace only that
			// generated row, never an existing target mission's work state.
			replaceWork := false
			if table == "issue_work" {
				if missionID, ok := row["mission_id"].(string); ok && restoredMissions[missionID] {
					replaceWork = true
					if _, err := tx.ExecContext(ctx, `DELETE FROM issue_work WHERE mission_id=?`, missionID); err != nil {
						return stats, fmt.Errorf("backup: replace generated work: %w", err)
					}
				}
			}
			query := fmt.Sprintf(
				"INSERT OR IGNORE INTO %s (%s) VALUES (%s)",
				quoteIdent(table),
				strings.Join(cols, ","),
				strings.Join(placeholders, ","),
			)
			if guard, ok := orphanGuardedChildren[table]; ok {
				// The parent may legitimately not have landed (see
				// orphanGuardedChildren); a row for a parent that is not
				// there would fail the deferred FK check and abort the
				// whole restore. Insert it only when the parent exists;
				// a row skipped here is a genuine, reported shortfall.
				query = fmt.Sprintf(
					"INSERT OR IGNORE INTO %s (%s) SELECT %s WHERE ? IS NULL OR EXISTS (SELECT 1 FROM %s WHERE id = ?)",
					quoteIdent(table),
					strings.Join(cols, ","),
					strings.Join(placeholders, ","),
					quoteIdent(guard.parent),
				)
				args = append(args, row[guard.column], row[guard.column])
			}
			if replaceWork {
				query = strings.Replace(query, "INSERT OR IGNORE", "INSERT", 1)
			}
			res, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return stats, fmt.Errorf("backup: insert into %s: %w", table, err)
			}
			// A driver that cannot report RowsAffected is assumed to have
			// inserted: over-reporting a clamp is a redundant warning,
			// under-reporting one is a security control that stayed quiet.
			landed := true
			n, affectedErr := res.RowsAffected()
			_, track := hooks.replayRows[table]
			if track && table == "workspace_artifact_creation_policy" {
				// Older bundles can predate the limit itself. A default supplied
				// by the target is not evidence of a saved source limit.
				_, hasLimit := row["chat_run_create_limit"]
				_, hasCap := row["chat_run_create_cap"]
				track = hasLimit && !hasCap
			}
			if track {
				// INSERT OR IGNORE leaves the previous last_insert_rowid in
				// place on a conflict. Read it only after a confirmed insert.
				if affectedErr != nil {
					return stats, fmt.Errorf("backup: count inserts into %s: %w", table, affectedErr)
				}
				if n > 0 {
					id, err := res.LastInsertId()
					if err != nil {
						return stats, fmt.Errorf("backup: inserted rowid for %s: %w", table, err)
					}
					hooks.replayRows[table] = append(hooks.replayRows[table], id)
				}
			}
			if table == pagePublicTokensTable && affectedErr != nil {
				// Whether the link is this restore's decides whether it is ended.
				return stats, fmt.Errorf("backup: count inserts into %s: %w", table, affectedErr)
			}
			if affectedErr == nil {
				stats.RowsInserted += int(n)
				tableInserted += int(n)
				landed = n > 0
			}
			// People are matched and counted on their own.
			if !landed && table != "users" {
				here, err := present.here(ctx, tx, table, row)
				if err != nil {
					return stats, err
				}
				if here {
					if stats.RowsHere == nil {
						stats.RowsHere = map[string]int{}
					}
					stats.RowsHere[table]++
				}
			}
			if table == "gridcraft_heads" {
				if !landed {
					return stats, fmt.Errorf("backup: workbook head did not insert")
				}
				if restoreWorkbookAudience {
					if err := finishRestoredGridCraftAudience(ctx, tx, row); err != nil {
						return stats, err
					}
				}
			}
			if landed && table == "hooks_config" && row["handler_kind"] == "shell" {
				receipt, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at)
					VALUES(lower(hex(randomblob(16))),?,NULL,'hook.host_review_required','hook',?,
					'{"reason":"restored host authority requires local review"}',strftime('%Y-%m-%dT%H:%M:%fZ','now'))`, row["workspace_id"], row["id"])
				if err != nil {
					return stats, fmt.Errorf("backup: record restored host hook review: %w", err)
				}
				if n, err := receipt.RowsAffected(); err != nil || n != 1 {
					return stats, fmt.Errorf("backup: restored host hook audit not inserted: rows=%d error=%v", n, err)
				}
			}
			if replaceWork && !landed {
				return stats, fmt.Errorf("backup: replacement issue work did not insert")
			}
			if table == "crews" && landed {
				if id, ok := row["id"].(string); ok {
					restoredImageCrews = append(restoredImageCrews, id)
					insertedCrewImages[id] = rowString(row, "cached_image")
				}
			}
			if table == "users" && landed {
				stats.UsersCreated++
				if pendingInstanceRoleDrop {
					stats.InstanceRolesDropped++
				}
			}
			if landed {
				entries.inserted(table, row)
			}
			if table == "missions" && landed {
				if id, ok := row["id"].(string); ok {
					restoredMissions[id] = true
				}
			}
			if landed {
				if _, present := legacySourceRow["chat_origin_id"]; !present && row["chat_origin_id"] != nil {
					legacyRecoveryRows = append(legacyRecoveryRows, legacyRecoveryRow{table, legacySourceRow, allowed})
				}
			}
			if pendingClamp != nil && landed {
				appendSecurityLevelClamp(&stats, *pendingClamp)
			}
		}
		if stats.RowsInsertedByTable == nil {
			stats.RowsInsertedByTable = map[string]int{}
		}
		stats.RowsInsertedByTable[table] += tableInserted
	}
	if err := entries.dropUnusedFiles(ctx, tx); err != nil {
		return stats, err
	}
	if err := checkChatDocumentTargets(ctx, tx, dump, true); err != nil {
		return stats, err
	}
	// Assignments precede pipeline_runs in FK-safe restore order. Revisit only
	// newly inserted legacy rows after their complete historical chain lands,
	// inside this transaction; never rewrite existing target work or renew epochs.
	for _, candidate := range legacyRecoveryRows {
		resolved, err := fenceLegacyRestoredWork(ctx, tx, candidate.table, candidate.row, candidate.allowed, legacyRestoreOrigins)
		if err != nil {
			return stats, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE "+quoteIdent(candidate.table)+" SET chat_origin_id=? WHERE id=? AND workspace_id=?", resolved["chat_origin_id"], candidate.row["id"], candidate.row["workspace_id"]); err != nil {
			return stats, fmt.Errorf("backup: recover historical origin: %w", err)
		}
	}
	// Settled once the insert pass is done, so the caller sees one number
	// for the whole restore. On an early error return above, the tx rolls
	// back and there is no restore to report skew about.
	stats.ColumnsDropped, stats.DroppedColumns = dropped.result()
	if hooks.RejectNoOp && stats.RowsSeen > 0 && stats.RowsInserted == 0 {
		return stats, ErrNoOpRestore
	}
	// Force-resolve deferred FK violations BEFORE preCommit. preCommit
	// is the docker-restore closure that mutates container filesystems;
	// without this scan a bad bundle (or schema-skew leaving an orphan
	// reference) would let docker write into the target and only fail
	// on tx.Commit() — leaving a half-restored container with no DB
	// rows describing it. PRAGMA foreign_key_check returns one row per
	// violation regardless of defer_foreign_keys, so it's the right
	// probe to run inside the open tx.
	if err := hooks.rights.putBack(ctx, tx, dump, &stats); err != nil {
		return stats, err
	}
	if hooks.PostInsert != nil {
		if err := hooks.PostInsert(ctx, tx); err != nil {
			return stats, fmt.Errorf("backup: post-insert hook: %w", err)
		}
	}
	if err := fenceRestoredWebAuthority(ctx, tx, dump, webEpochBefore); err != nil {
		return stats, fmt.Errorf("backup: fence restored web authority: %w", err)
	}
	if err := rotateDocumentDatabaseIdentity(ctx, tx); err != nil {
		return stats, err
	}
	if err := reconcileRestoredIssueOutbox(ctx, tx); err != nil {
		return stats, fmt.Errorf("backup: reconcile durable issue audit delivery: %w", err)
	}
	if err := retireRestoredPageGrants(ctx, tx, dump); err != nil {
		return stats, fmt.Errorf("backup: retire restored page grants: %w", err)
	}
	if err := endRestoredContentAccess(ctx, tx, dump); err != nil {
		return stats, fmt.Errorf("backup: end permissions to add content: %w", err)
	}
	if err := forgetAbsentProposers(ctx, tx); err != nil {
		return stats, fmt.Errorf("backup: clear absent proposers: %w", err)
	}
	if err := clearMissingPageAuthors(ctx, tx, dump); err != nil {
		return stats, fmt.Errorf("backup: clear missing page authors: %w", err)
	}
	if err := assertNoFKViolationsTx(ctx, tx); err != nil {
		return stats, err
	}
	if err := hooks.rights.inTrash().unharmed(ctx, tx); err != nil {
		return stats, err
	}
	if hooks.PreCommit != nil {
		if err := hooks.PreCommit(ctx); err != nil {
			return stats, fmt.Errorf("backup: pre-commit hook: %w", err)
		}
	}
	if len(restoredImageCrews) > 0 && imageUse.ReferenceProtectionEnabled() {
		unlanded, err := unlandedRestoredEnvironments(ctx, tx, insertedCrewImages)
		if err != nil {
			return stats, err
		}
		refs, err := resourcelifecycle.RestoredImageReferencesUnlanded(ctx, tx, time.Now(), unlanded, restoredImageCrews...)
		if err != nil {
			return stats, fmt.Errorf("backup: read restored image references: %w", err)
		}
		resolved, err := imageUse.Preserve(ctx, refs)
		if err != nil {
			return stats, fmt.Errorf("backup: retain restored environments: %w", err)
		}
		if stats.EnvironmentRebuilds, err = markMissingEnvironmentsForRebuild(ctx, tx, unlanded, resolved); err != nil {
			return stats, err
		}
	}
	if err := commitRestore(ctx, tx); err != nil {
		return stats, fmt.Errorf("backup: commit restore tx: %w", err)
	}
	committed = true
	return stats, nil
}

// commitRestore also names the cancellation that ended the transaction. When it
// was rolled back a moment before, Commit says only that it is over.
func commitRestore(ctx context.Context, tx *sql.Tx) error {
	err := tx.Commit()
	if err == nil {
		return nil
	}
	if cancelled := ctx.Err(); cancelled != nil && !errors.Is(err, cancelled) {
		return fmt.Errorf("%w: %w", cancelled, err)
	}
	return err
}

// assertNoFKViolationsTx runs PRAGMA foreign_key_check inside the
// open restore tx and surfaces a typed error on the first violation.
// Used to fail fast before the docker-restore preCommit so bundle/
// schema-skew problems don't leak into container side-effects.
//
// Aggregates up to 5 violations into the error message — enough to
// debug an orphan-graph problem without flooding the log if the
// bundle is wildly inconsistent.
func assertNoFKViolationsTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("backup: foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	const maxReport = 5
	var seen []string
	for rows.Next() {
		var childTable, parentTable sql.NullString
		var rowID sql.NullInt64
		var fkID sql.NullInt64
		if err := rows.Scan(&childTable, &rowID, &parentTable, &fkID); err != nil {
			return fmt.Errorf("backup: scan foreign key check: %w", err)
		}
		if len(seen) < maxReport {
			seen = append(seen, fmt.Sprintf("%s.rowid=%d → %s",
				childTable.String, rowID.Int64, parentTable.String))
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("backup: foreign key check iter: %w", err)
	}
	if len(seen) > 0 {
		return fmt.Errorf("backup: deferred FK violations after restore inserts: %s", strings.Join(seen, "; "))
	}
	return nil
}

// purgeTombstonesTx hard-deletes rows in table whose primary key
// matches a bundle row AND whose deleted_at is set. table is from
// the BackupTables allowlist (already quoteIdent-safe). rows are
// the bundle rows about to be re-inserted.
//
// Bound on the number of placeholders per statement so SQLite does
// not balk at the 999-variable default limit when a workspace has
// thousands of crews / agents in the bundle.
func purgeTombstonesTx(ctx context.Context, tx *sql.Tx, table string, rows []map[string]any) error {
	const chunkSize = 500
	ids := make([]any, 0, len(rows))
	for _, row := range rows {
		v, ok := row["id"]
		if !ok || v == nil {
			continue
		}
		ids = append(ids, v)
	}
	if len(ids) == 0 {
		return nil
	}
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		placeholders := make([]string, len(batch))
		for i := range batch {
			placeholders[i] = "?"
		}
		query := fmt.Sprintf(
			"DELETE FROM %s WHERE deleted_at IS NOT NULL AND deleted_at != '' AND id IN (%s)",
			quoteIdent(table),
			strings.Join(placeholders, ","),
		)
		if _, err := tx.ExecContext(ctx, query, batch...); err != nil {
			return fmt.Errorf("backup: purge tombstones in %s: %w", table, err)
		}
	}
	return nil
}

// tableExistsTx is like tableExists but runs on an already-open tx.
func tableExistsTx(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`,
		table,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// sortStrings is a local insertion sort so dbdump.go does not pull
// in the sort package just for RestoreDump determinism.
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// MarshalDump returns the JSON encoding of dump. Kept separate from the
// collector so runner.go can embed the bytes into the payload tar
// under db/dump.json.
func MarshalDump(dump *DBDump) ([]byte, error) {
	b, err := json.MarshalIndent(dump, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("backup: marshal dump: %w", err)
	}
	return b, nil
}

// UnmarshalDump parses a previously produced JSON dump.
func UnmarshalDump(data []byte) (*DBDump, error) {
	var d DBDump
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("backup: unmarshal dump: %w", err)
	}
	return &d, nil
}

// convertRestoreWaitpoints prepares existing identities on the restore transaction.
// Older recovery targets acquire the digest column in the startup migration.
func convertRestoreWaitpoints(ctx context.Context, tx *sql.Tx) (bool, error) {
	cols, err := tableColumns(ctx, tx, "pipeline_waitpoints")
	if err != nil {
		return false, fmt.Errorf("backup: probe waitpoint schema: %w", err)
	}
	if !cols["callback_token_hash"] {
		return false, nil
	}
	if err := database.ConvertWaitpointIdentities(ctx, tx); err != nil {
		return false, fmt.Errorf("backup: convert recovered waitpoints: %w", err)
	}
	return true, nil
}
