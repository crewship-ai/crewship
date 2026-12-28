package backup

import "sort"

// intent.go — authoritative allowlist of workspace-scoped tables and
// what backup should do with each one.
//
// Every workspace-scoped table the SQLite schema contains must have an
// entry here, otherwise CategoriseScopedTables surfaces
// ErrDiscoveryDrift at test time. That makes "we forgot to back up a
// new table" a CI failure rather than a silent data loss after a real
// restore.
//
// Three intents:
//
//	IntentInclude              — round-trip in the bundle
//	IntentExcludeOperational   — instance-local state (audit_logs,
//	                             backup_locks, scheduling state) that
//	                             MUST NOT be carried across restores
//	IntentExcludeRuntime       — populated by running services
//	                             (sessions, pairings, rate buckets) and
//	                             regenerates naturally on restore
//
// Globally-namespaced tables (`users`, `skills`, both keyed by UNIQUE
// constraints on human-readable columns) are NOT in this map — they
// don't get discovered via FK walk from workspaces. They're handled
// separately in dump.go through reverse-FK lookup: "users referenced
// by anything we just dumped" → include.

// BackupTableIntent is the source-of-truth allowlist. Order of entries
// is irrelevant; iteration order for dump/restore is computed by
// resolveInsertOrder via the FK graph so parents always land before
// children.
//
// Add a new entry every time a migration creates a workspace-scoped
// table. Drift detection catches the omission in tests so an oversight
// surfaces before a bundle ships missing rows.
var BackupTableIntent = map[string]ScopedTableIntent{
	"rc5_upgrade_report":            IntentExcludeRuntime, // installation-local upgrade observations
	"artifact_storage_global":       IntentExcludeRuntime, // instance-wide capacity counters and limits, never portable
	"instance_page_limits":          IntentExcludeRuntime, // instance-wide admin setting, never portable
	"craft_application_settings":    IntentExcludeRuntime, // instance-wide Word/Sheet/agents switches (#5315), never portable
	"artifact_storage_pages":        IntentExcludeRuntime, // derived Page/workspace accounting scope, not portable data
	"artifact_storage_workspaces":   IntentExcludeRuntime, // derived target-local capacity accounting
	"artifact_storage_reservations": IntentExcludeRuntime, // in-flight uploads never survive portable restore

	"artifact_data_collections":        IntentInclude,
	"artifact_data_documents":          IntentInclude,
	"artifact_entry_photos":            IntentInclude, // cleaned photos of a row; the bytes ride attachment-blobs/
	"artifact_entry_proposals":         IntentInclude, // what waits for the owner; the agent needs a new permission to go on
	"artifact_entry_approved":          IntentInclude, // what clients see of an entry while a change of it waits
	"artifact_entry_approved_photos":   IntentInclude,
	"artifact_data_runs":               IntentInclude, // bounded producer run history; started_by is erased with the identity
	"artifact_design_documents":        IntentInclude, // durable live Yjs content, including unsnapshotted edits; never awareness or authority
	"artifact_project_comments":        IntentInclude,
	"artifact_project_comment_tasks":   IntentInclude,
	"artifact_project_comment_replies": IntentInclude,
	"artifact_project_origins":         IntentInclude,
	"craft_agent_created_documents":    IntentInclude, // keeps the person's "agent edits off" with the document
	"artifact_project_run_consents":    IntentExcludeRuntime,
	"artifact_project_message_intents": IntentExcludeRuntime,
	"artifact_content_consents":        IntentExcludeRuntime, // the owner allows an agent again after a restore
	"artifact_content_requests":        IntentExcludeRuntime,
	"artifact_chat_refs":               IntentExcludeRuntime, // private chat references require fresh admission after a portable restore
	"chat_attachment_documents":        IntentInclude,        // saved chat file versions stay linked to their attachment
	"agent_files":                      IntentExcludeRuntime, // fresh attachment required for agent access on a target
	"artifact_message_refs":            IntentExcludeRuntime, // checked chat references must be re-admitted after restore, never replayed

	"artifact_version_heads": IntentInclude, // immutable storage family and separate latest/shared pins
	"artifact_version_blobs": IntentInclude, // binary project assets, encoded losslessly
	"artifact_versions":      IntentInclude, // all retained whole-project manifests
	"artifact_file_blobs":    IntentInclude, // digests of attached files; the bytes ride attachment-blobs/
	"artifact_version_files": IntentInclude, // immutable attached file list of every version

	"artifact_addresses":               IntentInclude,        // short addresses; only into their own workspace (keepOutArtifactAddresses)
	"artifact_client_releases":         IntentInclude,        // what clients of an App see
	"artifact_client_release_drawings": IntentInclude,        // the PDFs clients were given with it
	"artifact_client_recipients":       IntentInclude,        // clients; their links come back revoked (withoutClientLink)
	"artifact_client_answers":          IntentInclude,        // answers and drafts of clients and members
	"artifact_client_messages":         IntentInclude,        // messages with clients
	"artifact_client_sessions":         IntentExcludeRuntime, // sign-ins of clients never travel
	"artifact_library_publications":    IntentInclude,        // owner-selected published library version
	"artifact_library_pins":            IntentInclude,        // consumer's self-contained design-system copy
	"artifact_library_pin_files":       IntentInclude,        // fonts and licences the pin carries

	"mooring_authority_generations":  IntentExcludeRuntime, // target-local non-ABA tombstones never travel or reset in portable restore
	"mooring_page_grant_generations": IntentExcludeRuntime, // target-local (Page, recipient) grant tombstones never travel or reset in portable restore
	"workspace_member_retired_ids":   IntentExcludeRuntime, // target-local tombstones: a restored member row must meet them, not reset them
	"page_grant_retired_issuances":   IntentExcludeRuntime, // target-local tombstones: a restored grant must meet them, not reset them
	"workspace_member_removals":      IntentExcludeRuntime, // target-local removals: a restored membership must meet them, not reset them
	"mooring_delivery_gates":         IntentExcludeRuntime,
	"mooring_delivery_barriers":      IntentExcludeRuntime,
	"mooring_collab_documents":       IntentInclude, // durable collaboration state; no runtime capabilities
	"mooring_collab_tasks":           IntentInclude, // durable collaboration state; no runtime capabilities
	"mooring_collab_changes":         IntentInclude, // durable collaboration state; no runtime capabilities
	"mooring_collab_target_versions": IntentInclude,
	"mooring_collab_target_effects":  IntentInclude,
	"mooring_collab_operations":      IntentInclude,        // durable collaboration state; no runtime capabilities
	"mooring_collab_checkpoints":     IntentInclude,        // durable collaboration state; no runtime capabilities
	"mooring_collab_audit":           IntentInclude,        // durable collaboration state; no runtime capabilities
	"mooring_collab_artifact_edits":  IntentInclude,        // historical attribution DATA, never live authority
	"mooring_session_owners":         IntentExcludeRuntime, // process-bound owner capability requires fresh admission after restore
	"mooring_documents":              IntentInclude,        // durable generic application state
	"mooring_receipts":               IntentInclude,        // immutable history and idempotence evidence
	"mooring_intents":                IntentExcludeRuntime, // live human/run mandates never survive restore

	"mooring_edit_leases":           IntentExcludeRuntime, // target-local editor generation tombstones; no portable capabilities
	"mooring_edit_lease_workspaces": IntentExcludeRuntime, // issued target fences outlive Page deletion
	"mooring_edit_lease_requests":   IntentExcludeRuntime,

	"craft_version_ops":               IntentInclude,        // history of saved versions, with the same Page scope
	"craft_version_undos":             IntentInclude,        // durable Undo results
	"craft_version_signature_breaks":  IntentInclude,        // signature warnings for saved versions
	"craft_workbook_migrations":       IntentInclude,        // durable Sheet conversion and exact source references
	"sheet_calculation_confirmations": IntentExcludeRuntime, // a decision about that state; asked again after a restore
	"sheet_recalculations":            IntentExcludeRuntime, // state of formula results, made again from the stored file
	"craft_native_documents":          IntentInclude,        // immutable native compatibility pins, never runtime authority
	"craft_native_import_losses":      IntentInclude,        // what a Word import left out, the page's lasting record
	"crew_shared_documents":           IntentInclude,        // the crew's content access to a shared chat file's document
	"craft_native_proposals":          IntentInclude,        // reviewable document DATA; accept re-checks live rights and lease
	"craft_native_retired_attempts":   IntentExcludeRuntime, // fences in-flight save attempts of live admissions; never portable
	"craft_realtime_attempts":         IntentExcludeRuntime, // receipts and fences expire with the originating chat editor admission
	"content_previews":                IntentExcludeRuntime, // card previews, made again from the stored versions
	"artifact_drawings":               IntentExcludeRuntime, // drawings as PDF, made again from the attached files

	// Workbook content and immutable receipts travel; live authority does not.
	"gridcraft_heads":        IntentInclude,
	"gridcraft_operations":   IntentInclude,
	"gridcraft_revisions":    IntentInclude,
	"gridcraft_audit":        IntentInclude,
	"gridcraft_outbox":       IntentInclude,
	"gridcraft_intents":      IntentExcludeRuntime,
	"gridcraft_sessions":     IntentExcludeRuntime,
	"gridcraft_writer_fence": IntentExcludeRuntime,

	"private_artifact_chat_repairs":       IntentExcludeOperational, // what one repair of this installation changed
	"private_artifact_chat_repair_people": IntentExcludeOperational,
	"private_artifact_chat_repair_runs":   IntentExcludeOperational, // counts of each repair, never names

	"document_iteration_intents": IntentExcludeRuntime, // original live targeted-message grants never survive restore
	"document_creation_consents": IntentExcludeRuntime, // live creation permission must be freshly admitted after restore
	"slides_heads":               IntentInclude,
	"slides_revisions":           IntentInclude,
	"slides_receipts":            IntentInclude,
	"slides_object_ids":          IntentInclude,
	"slides_writer_fence":        IntentExcludeRuntime, // installation-local serialization singleton

	"document_creations":         IntentInclude, // durable provenance, never live creation consent
	"documents":                  IntentInclude,
	"document_updates":           IntentInclude,
	"document_receipts":          IntentInclude,
	"document_checkpoints":       IntentInclude,
	"document_comments":          IntentInclude,
	"document_proposals":         IntentInclude,        // reviewable agent proposals; accept re-checks live rights and the target
	"document_writer_fence":      IntentExcludeRuntime, // installation-local SQL serialization singleton
	"document_database_identity": IntentExcludeRuntime, // installation-local; rotated by every restore, never restored

	"workspace_artifact_creation_policy":    IntentInclude,
	"workspace_artifact_creation_crews":     IntentInclude,
	"artifact_run_principals":               IntentExcludeRuntime, // active chat/run admission must be freshly captured after restore
	"artifact_run_scope":                    IntentExcludeRuntime, // a run's bound references belong to its live admission
	"artifact_run_access":                   IntentExcludeRuntime, // what a run created or read belongs to its live admission
	"artifact_unattended_runs":              IntentExcludeRuntime, // a run without a human and its capability live only as long as the run
	"artifact_unattended_run_access":        IntentExcludeRuntime, // what such a run read belongs to its live record
	"restricted_workflow_recipe_bindings":   IntentExcludeRuntime, // frozen private recipe authority requires fresh admission after restore
	"restricted_workflow_provider_policies": IntentExcludeRuntime, // immutable provider policies belong to private queued authority
	"restricted_workflow_delegate_slots":    IntentExcludeRuntime, // active host delegation slots cannot survive restore
	"codex_login_proofs":                    IntentExcludeRuntime, // verified identity is bound to this host's credential generation
	"project_files":                         IntentInclude,
	"project_file_versions":                 IntentInclude,
	"project_file_blobs":                    IntentInclude,        // base64 TEXT bytes retain their immutable version digest
	"attempt_project_inputs":                IntentExcludeRuntime, // native input authority must be admitted anew after restore
	"access_context_delegations":            IntentExcludeRuntime, // classified cross-agent links require fresh attempt authority
	"restricted_workflow_jobs":              IntentExcludeRuntime, // copying private queue capsules must not replay paid work
	"restricted_workflow_attempt_roots":     IntentExcludeRuntime, // dispatch fences and stop identities belong to excluded work attempts; never transplant runtime authority
	"access_files":                          IntentExcludeRuntime, // classified outputs depend on excluded attempt authority
	"crew_access_preset_selections":         IntentInclude,        // informational crew choice, never execution authority
	"access_preset_selections":              IntentInclude,        // saved explicit intent, never execution authority
	"access_grants":                         IntentInclude,        // exact member/resource rights survive restore
	"access_context_dependencies":           IntentExcludeRuntime, // dependency authority requires fresh admission
	"access_context":                        IntentExcludeRuntime, // prompt context requires fresh admission
	"access_attempt_outcomes":               IntentExcludeRuntime, // own-attempt audit references excluded execution authority
	"access_attempts":                       IntentExcludeRuntime, // restoring a bundle must not revive execution capabilities
	"restricted_launches":                   IntentExcludeRuntime, // frozen execution payloads require fresh admission after restore
	"restricted_provider_bindings":          IntentExcludeRuntime, // provider authority must be admitted anew after restore
	"restricted_native_sessions":            IntentExcludeRuntime, // frozen context, issued reasoning and in-flight leases require fresh admission
	// Durable human collaboration: restore preserves history/ACL but suspends work.
	"workspace_conversations":              IntentInclude,
	"workspace_conversation_direct_pairs":  IntentInclude,
	"workspace_conversation_members":       IntentInclude,
	"workspace_conversation_messages":      IntentInclude,
	"workspace_conversation_agents":        IntentInclude,
	"workspace_conversation_agent_jobs":    IntentInclude,
	"workspace_conversation_continuations": IntentInclude,
	"workspace_conversation_activity":      IntentInclude,
	"workspace_conversation_outbox":        IntentInclude,

	// === Core entities (round-trip) =========================
	"crews":                    IntentInclude,
	"environment_revisions":    IntentInclude,        // provenance only; does not restore images or grant execution authority
	"service_operation_leases": IntentExcludeRuntime, // host provider admissions cannot be restored
	"service_backup_fences":    IntentExcludeRuntime, // host maintenance fences cannot be transplanted
	"service_runtime_intents":  IntentInclude,        // Durable user-requested service state.
	"agents":                   IntentInclude,
	"agent_skills":             IntentInclude,
	"agent_approval_owners":    IntentInclude, // who answers for the approvals of an agent without a creator
	// Who may not approve one credential request, and who set up what started a
	// run. The requests and runs stay on their instance. After a restore a
	// schedule, webhook or automation names nobody until it is saved again, so
	// what it asks for can only be rejected.
	"credential_request_origins":    IntentExcludeRuntime,
	"credential_request_exclusions": IntentExcludeRuntime,
	"run_trigger_authors":           IntentExcludeRuntime,
	"trigger_authors":               IntentExcludeRuntime,
	"agent_slug_reservations":       IntentInclude, // restored crew data under a slug stays out of reach of a new agent
	"crew_members":                  IntentInclude,
	"chats":                         IntentInclude,
	"chat_issue_proposals":          IntentInclude, // durable inert user intent and immutable source provenance
	"chat_proposal_operations":      IntentInclude, // source-owned idempotency receipts; no execution authority
	"agent_operations":              IntentInclude, // durable mutation results and provenance; not a bearer authority
	"issue_mutation_outbox":         IntentInclude, // source-transaction delivery intent; forks never resume effects
	"chat_entity_refs":              IntentInclude, // durable chat cards, including human deletion receipts
	"execution_origins":             IntentInclude, // durable provenance; a fork strips its admission receipt
	"agent_mcp_bindings":            IntentInclude,
	"journal_entries":               IntentInclude,
	// Replay receipts authenticate execution against this installation's
	// protected spool and run identities, which workspace bundles do not carry.
	// Their opaque fingerprints cannot be re-keyed for a forked workspace.
	// Visible output remains in journal_entries; whole-instance DB copies retain
	// receipts without transplanting them through the workspace restore path.
	"journal_replay_receipts": IntentExcludeRuntime,
	// journal_entry_priorities (v166) is the append-only ledger of operator
	// pin/permanent edits. It rides with journal_entries: without it a restored
	// bundle's live `priority` values would have no ledger to reconcile against,
	// and VerifyChain's priority check would read every historical edit as a
	// silent DB-level flip.
	"journal_entry_priorities": IntentInclude,
	// journal_chain_checkpoints (v152) records the HMAC-signed (seq, entry_hash)
	// of rows a legitimate compaction / pipeline-purge deleted mid-chain, so the
	// resulting seq gap verifies instead of reading as tampering. It is NOT
	// reconstructable (the removed rows are gone and the MAC needs the chain
	// key), so a bundle that round-trips journal_entries but drops the
	// checkpoints restores a chain whose every compacted gap VerifyChain now
	// reports as a break — the same failure mode journal_entry_priorities above
	// guards against. Direct workspace_id column, dumped via the generic filter.
	"journal_chain_checkpoints": IntentInclude,

	// === Credentials & secrets (round-trip; cipher preserved) ========
	"credentials":          IntentInclude,
	"credential_folders":   IntentInclude, // Vault folders and their reveal policy (ODCH-VLT-01)
	"agent_credentials":    IntentInclude,
	"credential_audit":     IntentInclude,
	"credential_rotations": IntentInclude,
	// Unfinished removals from this instance's running containers. Those
	// containers are not in a bundle, so neither is the retry list.
	"credential_file_cleanups": IntentExcludeRuntime,
	// OAuth polling sessions and refresh leases belong to this process.
	// Credential fields already preserve the sealed refresh material; the
	// monitor reconstructs its schedule after restore. Never restore a lease
	// or resume a device approval started on a different instance.
	"provider_login_refresh":      IntentExcludeRuntime,
	"provider_device_logins":      IntentExcludeRuntime,
	"provider_login_pools":        IntentInclude,
	"provider_login_pool_members": IntentInclude,
	// Observations survive process restarts but are instance-local; a restored
	// deployment must not inherit an old runtime's authentication verdict.
	"provider_login_availability": IntentExcludeRuntime,
	// Composio managed-integration provider config (encrypted API key per
	// workspace). Workspace-scoped; round-trips with the encrypted value.
	"composio_settings": IntentInclude,
	// Keeper watchdog governance (workspace toggle, security contact,
	// DENY-notify threshold). Workspace-scoped; plain columns, round-trips.
	"keeper_governance_settings": IntentInclude,
	// Data retention windows without a workspaces column (inbox, chats, Keeper decisions). Workspace data; round-trips.
	"retention_settings": IntentInclude,

	// === Files & memory (round-trip) ==========================
	// attachments is the single table behind every attached file — issue,
	// issue comment and chat — replacing the never-written chat_attachments
	// (dropped by 20260806194500_attachments.sql, and gone from this map with
	// it). The row is the METADATA: the blob itself lives under the storage
	// root at attachments/<workspace>/<sha[0:2]>/<sha>, outside the DB and
	// outside every crew container. Until attachmentblobs.go no part of a
	// bundle carried those files — this comment used to claim "the file half"
	// did, and every restore landed rows whose downloads 404'd. The bundle's
	// attachment-blobs/ section now carries one file per referenced sha256,
	// restore writes each back under the row's (post-remap) workspace id, and
	// a blob missing at create time is recorded in the manifest
	// (contents.attachments_missing + an incomplete item), never silent.
	"attachments":             IntentInclude,
	"chat_branches":           IntentInclude,
	"chat_participants":       IntentInclude,
	"chat_read_cursors":       IntentInclude,
	"message_reactions":       IntentInclude,
	"workspace_files":         IntentInclude,
	"memory_relations":        IntentInclude,
	"memory_health_snapshots": IntentInclude,

	// === Scheduling, webhooks, port exposures (round-trip) ==========
	"port_exposures":      IntentInclude,
	"scheduled_jobs":      IntentInclude,
	"backup_destinations": IntentInclude,
	// `webhooks`, `routines` and `schedules` used to sit here. No migration ever
	// created them (#2274): the real tables are pipeline_webhooks / page_webhooks,
	// pipelines and pipeline_schedules / scheduled_jobs, all classified in this map.
	"recurring_issues":   IntentInclude,
	"triage_rules":       IntentInclude,
	"workflow_templates": IntentInclude,
	"saved_views":        IntentInclude,

	// === Pages (round-trip) ===================================
	// PRD docs/specs/pages.md §10b.5 draws the line here: `crewship
	// export` carries the page SPEC only, because export moves
	// configuration between installs. A BACKUP is a whole-instance
	// snapshot, so it carries spec, grants, versions AND panel data —
	// "a page whose numbers vanish on restore would be a page nobody
	// trusts afterwards".
	// page_folders is how a workspace files its pages (#2527); a restore
	// that dropped it would hand every page back Unfiled, and pages.folder_id
	// points at it, so it cannot be left out without breaking the FK either.
	"page_folders": IntentInclude,
	// page_folder_acl is the folder's sharing (#2533), inherited by every
	// page in it: a restore that lost it would silently narrow who reaches
	// those pages, the same audit-trail loss page_grants guards against.
	"page_folder_acl": IntentInclude,
	"pages":           IntentInclude,
	"page_panels":     IntentInclude,
	"page_versions":   IntentInclude,
	// page_rule_authors names who each panel rule acts for. Without it a
	// restored page would have to work that out from its trimmed history.
	"page_rule_authors": IntentInclude,
	// page_question_holds says which execution_origins rows are questions about a
	// page. A routine saved from one must not start writing the page after a
	// restore (page_question_holds.go adds the questions whose message is kept).
	"page_question_holds": IntentInclude,
	// Durable draft metadata and revision audit. Source files live outside
	// SQLite; until file-phase integration, back up page_projects_path alongside
	// the DB (docs/prd/pages-apps-v1.md). Never silently drop the metadata.
	"page_project_publications": IntentInclude,
	"page_project_withdrawals":  IntentInclude,
	"page_project_live":         IntentInclude,
	"page_project_builds":       IntentInclude,
	"page_project_drafts":       IntentInclude,
	"page_project_revisions":    IntentInclude,
	// page_grants is the ACL. Dropping it on restore would silently
	// widen or narrow who can read a page, and `granted_by_user_id` is
	// NOT NULL precisely so a grant always names the human accountable
	// for it (§7.1b rule 1). A restore that loses that is a restore
	// that loses the audit trail.
	"page_grants": IntentInclude,
	// page_panel_data is the payload ring — the numbers themselves.
	// Bounded to 200 rows / 7 days per panel by internal/pages, so it
	// cannot make a bundle unbounded.
	"page_panel_data": IntentInclude,
	// page_public_tokens carries HASHES, never a usable secret, plus
	// each link's expiry and revocation. Carrying it keeps a published
	// link working across a restore; dropping it would silently break
	// every external reader an accountant or client was given, with no
	// error anyone would see until they clicked.
	"page_public_tokens": IntentInclude,
	// page_webhooks is the inbound-webhook table (§10b.5c) and it is the same
	// judgement as page_public_tokens above, reached the same way. It carries a
	// SHA-256 DIGEST and never a usable secret — there is no cleartext column in
	// the schema at all — so a bundle is not a credential store, and a reader of
	// the dump learns which integrations exist, never how to be one.
	//
	// Carrying it is the choice that makes a restore honest. A page webhook is
	// wired into something outside this instance: a cron on a box we do not own,
	// a Zapier step, a PLC gateway, a GitHub Action secret. None of those is
	// re-issued by a restore, and none of them reports an error anybody here
	// would see — dropping the table would leave every external producer POSTing
	// into a 404 while the panel quietly went stale, which is precisely the
	// failure §4's freshness contract exists to surface rather than to cause.
	// The row also carries created_by_user_id (the human accountable for the
	// capability, §7.1b rule 1) and revoked_at: a restore that lost those would
	// resurrect tokens somebody had deliberately pulled, and lose the audit
	// trail that says who issued what.
	//
	// Restoring a digest hands the restored instance no authority the source did
	// not have: the token still writes exactly one panel, and its authority is
	// re-derived from its issuer's CURRENT standing on every fire, so a bundle
	// restored into a workspace where that human is not a member yields a token
	// that holds nothing.
	"page_webhooks": IntentInclude,
	// page_panel_alerts is the edge a lapse was already reported on: one row
	// per (panel, gate) while an alert is open, deleted on recovery. It rides
	// the bundle because dropping it is not neutral in either direction — a
	// restore without it re-opens an issue on the next sweep for an outage a
	// human already closed by hand, and it carries the issue_id that makes the
	// recovery entry able to name what it is closing.
	"page_panel_alerts": IntentInclude,
	// `hooks` used to sit here; the table is hooks_config (#2274).
	"labels":                     IntentInclude,
	"milestones":                 IntentInclude,
	"projects":                   IntentInclude,
	"project_guest_issue_intake": IntentInclude,

	// === Eval / training (round-trip) =========================
	"eval_runs":           IntentInclude,
	"gate_reward_history": IntentInclude,
	"missions":            IntentInclude,
	// `agent_runs` used to sit here. v61 (drop_agent_runs) folded it into
	// journal_entries and dropped the table (#2274); its archive snapshot is the
	// IntentExcludeOperational entry below.

	// === Operational state (DO NOT export) ==========================
	"audit_logs": IntentExcludeOperational,
	// Full database snapshots retain the private chat run archive. Portable
	// workspace and crew exports omit its more tightly scoped diagnostics.
	"chat_run_audits":         IntentExcludeOperational,
	"chat_sheet_apply_audits": IntentExcludeOperational,
	// Idempotency answers for Answer again / edit last message expire after a
	// day and name a person's request on this instance only.
	"chat_rerun_requests": IntentExcludeRuntime,
	// Idempotency answers of agent writes through the Craft agent tools; a
	// request id names one run's call on this instance only.
	"craft_agent_requests": IntentExcludeRuntime,
	// Ten-minute questions to the person about one agent call.
	"craft_agent_confirmations": IntentExcludeRuntime,
	// What one chat message was about (open or named document), read-only;
	// a restore must not hand an old message a document again.
	"craft_agent_message_documents": IntentExcludeRuntime,
	"craft_agent_consent_off":       IntentExcludeRuntime,
	// How long a run on this instance may last; no run survives a restore.
	"agent_run_ends": IntentExcludeRuntime,
	// Derived from the transcript by the next run's context build.
	"chat_context_summaries": IntentExcludeRuntime,
	"backup_locks":           IntentExcludeOperational,
	"backup_catalog":         IntentExcludeOperational,
	// backup_restore_origins records "this workspace was created by
	// restoring that bundle" so the DR resume can be authorised on
	// evidence (#1716). It is a fact about THIS instance's history: a
	// bundle that carried it forward would assert to the next instance
	// a lineage that instance never had, and allowRestore would then
	// authorise a resume against it.
	"backup_restore_origins":   IntentExcludeOperational,
	"journal_entries_archived": IntentExcludeOperational,
	"journal_embeddings":       IntentExcludeOperational,
	"agent_runs_archive":       IntentExcludeOperational,
	// keeper_aux_settings is instance-global evaluator wiring — one row per
	// Keeper slot for the whole server, no workspace_id. It sat in
	// NonBackedUpTables until #1554 gave the table a credential_id FK into
	// `credentials`; because credentials ARE workspace-scoped, the reverse-FK
	// walk in DiscoverScopedTables now reaches this table from `workspaces` and
	// requires an entry here (the deny-list only covers tables discovery never
	// finds, and the two maps are pinned disjoint).
	//
	// The classification is unchanged by that move: still "do not export".
	// Carrying these rows across a restore would repoint the TARGET instance's
	// evaluators at the source's models and at a credential id that means
	// nothing in the target's vault — and these five slots are the PAID half of
	// the Keeper stack, so the damage is a silent spend against the wrong
	// subscription rather than a cosmetic drift.
	//
	// One thing to settle BEFORE anyone flips this to IntentInclude (#1973):
	// credential_id is the table's only route to a workspace and it is
	// nullable, so a scope filter built from it omits every slot not tied to a
	// credential — which is most of them. That filter is computed and thrown
	// away today precisely because the table is excluded, and
	// TestScopedFilters_NeverTraverseANullableFK starts failing on this table
	// the moment that stops being true. Including it means giving it a real
	// scope column, not just changing the constant here.
	"keeper_aux_settings": IntentExcludeOperational,

	// === Runtime state (regenerates on restore) =====================
	// The durable work ledger. Runtime, not bundle data, and the distinction
	// matters more here than usual: a restored bundle carrying queued work
	// would RUN it, in a workspace that is a copy of the one that accepted it.
	// The delivery that produced it is long gone, the sender has been answered,
	// and the external effects it is about to repeat already happened once.
	// A restore should come up with an empty queue and let real deliveries fill
	// it, which is what "regenerates naturally" means for this table.
	"work_items":                IntentExcludeRuntime,
	"work_attempts":             IntentExcludeRuntime,
	"run_failure_notice_outbox": IntentExcludeRuntime,
	"run_failure_notice_state":  IntentExcludeRuntime,
	"work_events":               IntentExcludeRuntime,
	"external_operations":       IntentExcludeRuntime,
	// The delivery ledger is an operational record of what this instance
	// received, including raw request bodies. Carrying it into a fork would
	// duplicate another instance's inbound history under a new workspace, and
	// the dedup keys it holds are only meaningful against the work items above,
	// which do not travel either.
	"webhook_deliveries": IntentExcludeRuntime,
	// Receipt identities refer to this instance's pipeline runtime history.
	"routine_webhook_receipts": IntentExcludeRuntime,
	// Signal delivery outcomes hold the sender's delivery ids and the run ids of
	// this instance; both only mean something against its own runtime history.
	"pipeline_signal_deliveries": IntentExcludeRuntime,
	// Undelivered chat turns waiting for their session. These ARE user words,
	// which is the argument for including them — but they are addressed to a
	// live session and a work item that do not survive the restore, so a
	// restored mailbox would be a queue of messages with nowhere to go. The
	// delivered ones are already in workspace_conversation_messages, which does
	// round-trip.
	// Agent read receipts bind an actual local run. A restored fork must not
	// claim that its newly mapped work was read by a historical runtime.
	"agent_inbox_receipts":    IntentExcludeRuntime,
	"agent_inbox_run_sources": IntentExcludeRuntime,
	"session_mailbox":         IntentExcludeRuntime,
	"chat_read_shares":        IntentExcludeRuntime, // short-lived bearer links must not revive in a restored copy
	// Chat v5 queue (B4) and credential waits (B9): messages addressed to a
	// live run of THIS instance. A restored copy must not start them; their
	// authors resend in the restored workspace.
	"crew_file_grants":              IntentInclude,        // who may open which crew file
	"crew_file_events":              IntentInclude,        // crew file activity
	"crew_file_trash":               IntentInclude,        // the crew file trash follows the restored bytes
	"crew_network_requests":         IntentInclude,        // request history and human approvals
	"crew_network_request_feedback": IntentInclude,        // reasons associated with the source chat
	"crew_network_request_runs":     IntentExcludeRuntime, // current-run authority must be re-established after restore
	"chat_queued_messages":          IntentExcludeRuntime,
	"chat_credential_waits":         IntentExcludeRuntime,
	"chat_ask_followups":            IntentExcludeRuntime,
	// Safe-retry records of accepted sends (client_message_id): they answer
	// a retry to THIS instance; a restored copy starts fresh, like its queue.
	"chat_send_acceptances": IntentExcludeRuntime,
	// New-chat first-send idempotency keys (Chat v5 B10): retry protection for
	// a request in flight; a restored copy starts fresh.
	"chat_start_requests": IntentExcludeRuntime,
	// "Remember from this chat" saves (Chat v5): the Undo record of lines
	// written to memory files. The lines themselves are in the backed-up
	// memory tree; Undo is a just-saved affordance and starts fresh.
	"chat_memory_saves": IntentExcludeRuntime,

	// The memory revision anchor and mutation ledger. Excluded, and the cost is
	// worth stating because it is not zero.
	//
	// The canonical markdown and its version blobs DO travel in the bundle, so a
	// restore has the content. What it does not have is the revision each file
	// was at. That is survivable by construction rather than by luck:
	// ReadCanonical reports drift only when an anchor EXISTS and disagrees with
	// the file, so a restored workspace with no anchors reads cleanly at
	// revision 0 and the first append establishes revision 1 — the same path a
	// brand-new key takes. A guaranteed replace is unavailable until then, which
	// is already documented behaviour rather than a new hole.
	//
	// Including them would be worse. A pending intent row is the thing that
	// blocks a second writer to a key while recovery is possible, so a restored
	// intent would block every write to that key in the new workspace until a
	// recovery pass looked at a temp file from another machine and gave up. And
	// the idempotency keys are only meaningful against the operations that
	// created them, which do not travel either.
	//
	// What IS lost is mutation provenance across a restore — who changed what,
	// when, and what corrected or retracted it. Carrying that would mean
	// separating the provenance history from the intent state machine, which is
	// a schema change and not a classification choice.
	"memory_revisions": IntentExcludeRuntime,
	"memory_mutations": IntentExcludeRuntime,

	"user_sessions": IntentExcludeRuntime,
	// Which session each browser opened last; without the sessions it says nothing.
	"browser_sign_ins": IntentExcludeRuntime,
	"cli_pairings":     IntentExcludeRuntime,
	// keeper_requests carries the same caveat as keeper_aux_settings above
	// (#1973): its only FKs out are a nullable credential_id and a nullable
	// requesting_agent_id — requesting_crew_id is a bare TEXT column with no
	// foreign key, so the walk cannot see it — and there is no NOT NULL route
	// to a workspace to prefer. Safe while excluded; not safe to include as-is.
	"keeper_requests": IntentExcludeRuntime,
	// keeper_request_events (v166) is the append-only transition ledger behind
	// keeper_requests. It follows its projection: both are per-instance runtime
	// audit, not portable workspace configuration, and a restored bundle should
	// not carry another instance's keeper decision history.
	"keeper_request_events": IntentExcludeRuntime,
	// `rate_buckets` used to sit here; no migration ever created it (#2274).
	"agent_status": IntentExcludeRuntime, // live status; agent boots IDLE
	// `notifications` sat here until #1751 dropped the table: it was the
	// entity-scoped in-app feed, and nothing outside a test ever inserted a
	// row. A classification for a table that no longer exists is a claim the
	// totality guard cannot check, so it goes with the table.

	// === Outbound notifications (#1412) =============================
	// These tables carry only a plain workspace_id column (no FK to
	// workspaces), so the FK-walk discovery never surfaces them — they
	// are dumped via their explicit BackupTables entries, not discovery.
	// notification_channels (v133) is the provider/route config a
	// workspace configured; user_notification_prefs (v161) is each
	// operator's per-category × channel routing matrix. Both are durable
	// user configuration that MUST survive a restore — losing them
	// silently unsubscribes everyone. notification_deliveries (v161) is
	// the outbox/delivery LOG (dedup keys, retry counters, sent_at) —
	// operational telemetry that regenerates as new events fire, so it
	// does NOT ride bundles.
	// notification_channel_agents (v170) is the agent↔channel grant table:
	// which agents a human allowed to post to which channel. Dropping it on
	// restore would silently revoke every agent's ability to notify, and the
	// symptom — an agent quietly failing to reach anyone — is exactly the kind
	// nobody notices until it matters.
	"notification_channels":       IntentInclude,
	"user_notification_prefs":     IntentInclude,
	"notification_channel_agents": IntentInclude,
	"notification_deliveries":     IntentExcludeOperational,

	// notification_templates is the operator's own wording for what those
	// notifications SAY — authored configuration in the same sense as the
	// channels themselves. Losing it on restore would silently revert every
	// message to the shipped default, and the only symptom would be that the
	// words changed, which no alert catches.
	//
	// Listed separately from the block above because it does NOT share that
	// block's premise: it declares workspace_id REFERENCES workspaces(id), so
	// the FK walk DOES reach it and a --replace restore clears it. Sitting
	// under a comment saying discovery never surfaces these tables read as a
	// claim about this one too. See TestReplace_DiscoversNotificationTemplates.
	"notification_templates": IntentInclude,

	// === Discovered via drift detection (2026-05-25) ===============
	// Every workspace-scoped table the FK walk currently surfaces.
	// Default classification leans toward IntentInclude because the
	// risk of silent data loss (admin restores expecting "everything"
	// and gets a partial state) outweighs the risk of carrying a
	// row across instances. Anything that's clearly operational
	// (audit-like, retry counters, telemetry) is excluded explicitly.
	"agent_config_history": IntentInclude,
	"approvals_queue":      IntentInclude,
	"demo_release_samples": IntentInclude,
	// automations are user-authored rules: "when this happens, run that".
	// Same class as pipelines — configuration a person wrote and would have to
	// write again, not derived state. A restore that silently comes back with
	// no automations is the worst version of this failure, because everything
	// still works and simply stops happening by itself.
	//
	// Soft-deleted rows ride along (deleted_at is a column, not a filter here).
	// That is deliberate: internal/chain reads deleted rules to explain runs
	// they caused, so dropping them on restore would make restored history
	// unexplainable.
	"automations":                       IntentInclude,
	"assignments":                       IntentInclude,
	"budget_limits":                     IntentInclude,
	"captain_chats":                     IntentInclude,
	"checkpoints":                       IntentInclude,
	"cost_ledger":                       IntentInclude,
	"restricted_preflight_reservations": IntentExcludeRuntime, // immutable live source authority; never restore runnable reservations
	"restricted_cost_reservations":      IntentExcludeRuntime, // ledger debit survives; restored reservations cannot release it
	"credential_crews":                  IntentInclude,
	// Both new with the credentials-V2 work. They hold durable user content
	// and losing them on restore is silent: a multi-part credential comes
	// back with its primary value and no access key id or region, and every
	// agent loses the slot mapping that told it which account to use. The
	// credential itself would restore fine, which is what makes the loss hard
	// to notice.
	"credential_bindings":    IntentInclude,
	"credential_fields":      IntentInclude,
	"crew_connections":       IntentInclude,
	"crew_mcp_servers":       IntentInclude,
	"crew_templates":         IntentInclude,
	"feature_flag_overrides": IntentInclude,
	// gdpr_actions MUST roundtrip. The table records Art. 15
	// (access) / Art. 17 (deletion) compliance events with required
	// `reason` fields — a regulator audit reading "we lost the
	// GDPR log on a restore" is not a defensible posture.
	"gdpr_actions": IntentInclude,
	"hooks_config": IntentInclude,
	"inbox_items":  IntentInclude,
	// inbox_item_reads (A7, PRD-ISSUES-AND-ROUTINES-2026.md §9.7) is the
	// per-user "did THIS person read THIS item" marker. IntentInclude, not
	// operational: unlike notification_deliveries (dedup/retry state that
	// must NOT survive a restore, or a resent notification looks like a
	// dupe), losing this table on restore is a real UX regression a real
	// user would notice — every previously-triaged inbox item reappears as
	// unread for every workspace member, exactly the "silently unsubscribes
	// everyone" harm notification_channels/user_notification_prefs are
	// IntentInclude to avoid. No workspace_id column (scoped transitively
	// through inbox_item_id, which is NOT NULL — see the migration and
	// dbdump.go's workspaceFilterSQL chat_read_cursors precedent), so it
	// also needs the explicit BackupTables + workspaceFilterSQL entries;
	// discovery alone would find it (FK walk through inbox_items) but intent
	// classification and the actual dump both key off those two.
	"inbox_item_reads": IntentInclude,
	"issue_counters":   IntentInclude,
	// Current human holds must survive restore, or agents could resume without consent.
	"issue_work":       IntentInclude,
	"issue_executions": IntentInclude,
	// issue_agent_sessions (PRD-ISSUES-AND-ROUTINES-2026 §9.2, work package
	// B1, #2332) is the durable cursor an agent holds on one issue —
	// last_consumed_seq, state, agent_version. IntentInclude, the same
	// classification as assignments (its nearest analogue: run-state that a
	// user would notice missing): losing it on restore does not just drop
	// bookkeeping, it makes a restored instance re-open a session an agent
	// had already been working in and lose the cursor into what it had and
	// had not read. Contrast notification_deliveries
	// (IntentExcludeOperational) — that table's whole job is dedup/retry
	// state where surviving a restore would look like a resent duplicate;
	// this table's job is closer to "which comments has this agent seen",
	// which is exactly the kind of state notification_channels/
	// user_notification_prefs are IntentInclude to avoid silently losing.
	"issue_agent_sessions": IntentInclude,
	// agent_session_checkpoints (PRD-ISSUES-AND-ROUTINES-2026 §9.5, work
	// package B5, #2345) is the resumable state a session actually needs to
	// avoid redoing finished work (§18 scenario 7: "an agent resumes an
	// issue after 7 simulated days ... no repeated completed work"). F37's
	// "decide, in writing" question, answered the same way issue_agent_sessions'
	// own comment above answers it: contrast notification_deliveries
	// (IntentExcludeOperational) — that table's job is dedup/retry state
	// where losing it on restore looks like a resent duplicate, self-healing
	// on the next real event. A checkpoint has no "next real event" that
	// regenerates it: it is the ONLY record of what an agent had already
	// finished, and dropping it on restore does not look like anything is
	// missing — it looks like the agent forgot, which is precisely the
	// defect B5 exists to close (F14/F15). IntentInclude.
	//
	// GDPR (§16.1): checkpoint_json is scrubbed for secrets before persist
	// (checkpointScrubber, issue_checkpoints.go — the same "scrub before
	// persist" rule §16 names for mission_activity.payload_json), but it is
	// NOT added to the data_subject_id/erasure cascade. Same reasoning B1
	// gave for mission_activity and issue_agent_sessions: the free-text
	// fields (done/plan/facts/blockers/next_step) are AGENT-authored
	// derived state keyed to session/run ids, not user-authored text a
	// person wrote — the same class of content mission_activity.payload_json
	// already carries without a cascade entry.
	"agent_session_checkpoints": IntentInclude,
	"memory_proposals":          IntentInclude,
	// onboarding_proposals is the crew a setup agent proposed and a human
	// approved. Included rather than denied because the row IS the audit
	// record of that decision: the whole design turns on the card the human
	// read being byte-identical to what executed, and a restore that dropped
	// the proposals would keep the crews while losing the only evidence of
	// who agreed to them and on what terms.
	"onboarding_proposals": IntentInclude,
	"memory_versions":      IntentInclude,
	"message_feedback":     IntentInclude,
	"mission_activity":     IntentInclude,
	// mission_code_links is the issue → pull-request/merge-request link
	// (link-first Git integration). It round-trips: the link is a fact the
	// user asserted, the same class as mission_relations, and the fetched
	// state it carries is a cache that the next refresh rewrites anyway.
	// credential_id may dangle after a restore into an instance whose
	// credentials differ — the column is ON DELETE SET NULL and nothing
	// authorises on it, so a stale id costs a re-resolve, not a leak.
	"mission_code_links": IntentInclude,
	"mission_comments":   IntentInclude,
	// mission_comment_mentions is the RESOLVED @mention set of a comment —
	// which agents a comment named, in order, and what the dispatch trigger
	// did about each. It rides with mission_comments: the bodies round-trip,
	// and re-deriving the set on restore would mean re-parsing every comment
	// (and, worse, would silently invent mentions for agent ids that resolve
	// differently in the restored instance). The dispatch columns are history,
	// not live state — a restored 'refused' row records that a cap said no at
	// the time, which is exactly the fact an operator reads it for.
	//
	// F37 DECISION (PRD-ISSUES-AND-ROUTINES-2026 §9.3/§16.1, work package B2,
	// #2337): this table is now ALSO the delivery table — event_id, state,
	// claimed_by_run_id, priority (20260904145200_deliveries_widen.sql). §9.3
	// explicitly flags that notification_deliveries, the table this design
	// copies its claim/consume shape from, is IntentExcludeOperational, and
	// asks whether the same classification should apply here. It does NOT:
	// notification_deliveries excludes because it is disposable — "operational
	// telemetry that regenerates as new events fire" (this file's own comment
	// on it) — and mission_comment_mentions is the opposite of disposable, for
	// the reason stated above (re-deriving it is not just expensive, it is
	// WRONG on a restored instance whose agent ids resolve differently).
	// Splitting the table in two — an excluded delivery-state shard and an
	// included mention-history shard — is exactly what §9.3 says not to do
	// ("generalise mission_comment_mentions... do not create
	// agent_deliveries"), so IntentInclude stays, for the whole table.
	//
	// The honest cost, stated per §16.1's "decide, in writing" requirement:
	// exactly-once (I1) survives a CRASH unconditionally — the UNIQUE(event_id,
	// agent_id) claim CAS a live process replays after a restart cannot
	// double-claim a row it already holds. It survives a RESTORE differently:
	// a restore returns mission_comment_mentions and assignments together, from
	// the same snapshot, so a restored 'claimed' row's claimed_by_run_id never
	// dangles — but any run that was in flight between the backup and the
	// crash is gone, by definition of what a restore is, and the delivery it
	// claimed is left 'claimed' with no run that will ever finish it. B2 ships
	// no lease/reap mechanism (that is B4, §9.4's lease_owner/lease_expires_at)
	// — until it lands, such a row simply sits 'claimed' after a restore, and
	// an operator has to notice and re-mention rather than the system
	// self-healing it. That gap is real, it is the honest trade-off named
	// above (keeping the audit trail intact costs the automatic recovery
	// notification_deliveries would have gotten for free), and it closes when
	// B4's sweeper starts reaping expired leases instead of relying on the
	// process that held them still being alive.
	"mission_comment_mentions": IntentInclude,
	"mission_labels":           IntentInclude,
	"mission_proposals":        IntentInclude,
	"mission_relations":        IntentInclude,
	"mission_tasks":            IntentInclude,
	"peer_card_audit":          IntentExcludeOperational, // audit trail
	"peer_cards":               IntentInclude,
	"agent_user_preferences":   IntentInclude,
	// pending_runs holds deferred/debounced triggers waiting to fire
	// (delay/ttl/priority). A pending row is a scheduled future run —
	// durable, like a waitpoint; dropping it on restore loses queued work.
	"pending_runs":  IntentInclude,
	"pipeline_runs": IntentInclude,
	// pipeline_routine_state = durable cross-run watermarks per (pipeline,
	// schedule) (v155); dropping it on restore makes routines reprocess from
	// scratch or lose their "since last run" cursor.
	"pipeline_routine_state": IntentInclude,
	// pipeline_run_step_outputs (v159) is the normalized per-step
	// projection that replaced pipeline_runs.step_outputs_json on the hot
	// write path — same durability class as pipeline_runs itself (it's
	// the run-detail waterfall's data), and cascade-deletes with its run.
	"pipeline_run_step_outputs": IntentInclude,
	// routine_step_effects (#5332): the committed write of a routine step,
	// recorded with it so a resumed step replays instead of writing again.
	// Same durability class as the step outputs; cascade-deletes with its run.
	"routine_step_effects":     IntentInclude,
	"pipeline_step_executions": IntentInclude,
	"pipeline_run_artifacts":   IntentInclude,
	"pipeline_schedules":       IntentInclude,
	// pipeline_tags = routine-DEFINITION discovery tags (v125).
	"pipeline_tags":     IntentInclude,
	"pipeline_versions": IntentInclude,
	"pipeline_drafts":   IntentInclude,
	// pipeline_waitpoints holds suspended-workflow state (pending
	// approval tokens, event-wait, decision_payload, timeout_at).
	// These are DURABLE state — a "pending" waitpoint is a real
	// suspended pipeline run with a token an approver still holds.
	// Dropping these on restore breaks every in-flight workflow.
	// Initial classification (IntentExcludeRuntime) was wrong.
	"pipeline_waitpoints": IntentInclude,
	"pipeline_webhooks":   IntentInclude,
	"pipelines":           IntentInclude,
	// routine_folders / routine_templates / routine_test_results are routine
	// organisation and authoring data a restored workspace is expected to
	// keep: folders group the routines, templates are saved definitions, and a
	// test result is the proof a draft or version was tested.
	"routine_folders":        IntentInclude,
	"routine_folder_members": IntentInclude,
	"routine_templates":      IntentInclude,
	"routine_test_results":   IntentInclude,
	// waitpoint_trust_grants = standing "stop asking me" decisions an
	// operator made on a specific gate. Durable governance state, not
	// runtime: dropping these on restore silently re-arms every gate the
	// operator deliberately disarmed, and the restored instance starts
	// blocking runs that used to flow. Restoring them is safe because
	// each is pinned to a definition_hash — if the routine's definition
	// did not survive the restore identically, the grant matches nothing.
	"waitpoint_trust_grants": IntentInclude,
	// routine_step_overrides = per-step prompt/model overrides (v123);
	// run_tags = per-run labels (v122). Both durable workspace state.
	"routine_step_overrides": IntentInclude,
	// routine_http_credential_approvals = which http steps an OWNER/ADMIN
	// approved to send a credential to their URL (credentials v2). Durable
	// governance state: dropping it would refuse those steps after restore.
	"routine_http_credential_approvals": IntentInclude,
	// routine_version_approvals = which version of a routine a person approved.
	// Without it a restored schedule pinned to an older version stops.
	"routine_version_approvals": IntentInclude,
	"run_tags":                  IntentInclude,
	"skill_invocations":         IntentExcludeOperational, // telemetry
	"subscriptions":             IntentInclude,
	"user_models":               IntentInclude, // durable per-operator model
	"user_model_provenance":     IntentInclude, // where each operator-model fact came from (#1693); rides with the model
	"user_peer_consent":         IntentInclude,
	"workflow_states":           IntentInclude,
	"workspace_invitations":     IntentInclude,
	"workspace_mcp_servers":     IntentInclude,
	"workspace_members":         IntentInclude, // who can access — must restore
}

// NonBackedUpTables is the explicit deny-list: every real table that is NOT
// workspace-scoped bundle data and therefore has no BackupTableIntent entry.
//
// It is the other half of the totality guard (intent_totality_test.go): that
// test asserts EVERY table in the real migrated schema is a deliberate decision
// — either "back up" (a BackupTableIntent entry) or "do not" (an entry here).
// A new migration whose table lands in neither list fails the build, which is
// what turns the twice-seen silent-data-loss class (#1437, #1444) into a red
// build instead of a missing-rows surprise after a real restore.
//
// Adding a table HERE is a decision that it must not ride workspace bundles. If
// a table carries workspace_id / crew_id and holds durable USER content, it
// almost certainly belongs in BackupTableIntent (IntentInclude) + BackupTables
// instead — this guard's own audit moved journal_chain_checkpoints out of here
// for exactly that reason.
//
// Pure-mechanical tables (sqlite_*, the _migrations ledger, FTS5 shadow tables)
// are skipped by pattern in the guard and deliberately NOT listed here.
var NonBackedUpTables = map[string]struct{}{
	"mooring_session_writer_fence": {}, // installation-local serialization singleton, recreated by migration
	// ── Global / cross-workspace identities. No workspace_id; keyed by global
	//    unique columns. users/workspaces/skills are dumped (if at all) via the
	//    special-cased head of BackupTables, not the workspace-scoped intent map.
	"users":                 {}, // global identity (dumped via reverse-FK in BackupTables)
	"workspaces":            {}, // the anchor itself, not a scoped child
	"skills":                {}, // global catalog, re-seeded on boot (SeedBundledSkills)
	"skill_reviews":         {}, // reviews OF global skills — global, not per-workspace
	"plans":                 {}, // global billing-tier catalog (Stripe price ids, limits)
	"host_resource_samples": {}, // legacy dashboard telemetry table; retained for deployed migration compatibility, no new writes

	// ── Auth / session / token state. Per-user or per-device; never part of a
	//    portable workspace bundle, regenerated by signing in again.
	"accounts":            {}, // linked auth accounts
	"sessions":            {}, // web sessions (user_sessions is separately IntentExcludeRuntime)
	"verification_tokens": {}, // email/verification nonces
	"oauth_states":        {}, // OAuth CSRF nonce, ephemeral
	"user_preferences":    {}, // per-user UI prefs, not workspace content
	"cli_tokens":          {}, // CLI auth tokens (device-local secrets)
	"cli_token_uses":      {}, // CLI token usage log

	// ── Instance-global configuration & operational state. Local to THIS
	//    instance; carrying it across a restore would clobber the target's own.
	"app_settings":                     {},
	"instance_config":                  {},
	"rate_limit_overrides":             {}, // instance-global limiter tuning (v168); must not clobber the target's own on restore
	"keeper_runtime_settings":          {}, // instance-global judge wiring; a restored workspace must not repoint the target's gatekeeper at the source's model server
	"instance_audit_logs":              {}, // instance-level admin actions (Admin › People & workspaces); the target instance keeps its own trail
	"account_access_reviews":           {}, // accounts this installation's own upgrade suspended or listed
	"instance_audit_notice_deliveries": {}, // instance-level audit notification bookkeeping; retained by whole-database instance bundles
	// restore_reports records every restore / dry run / drill THIS instance
	// ran. Instance bookkeeping, like backup_catalog: a bundle carrying it
	// would hand the target a restore history it never had.
	"restore_reports": {},
	// backup_plans / backup_runs are the instance's backup schedule and its
	// run history: instance-level, no workspace FK, and a bundle carrying
	// them would hand the target a schedule it never set and a history of
	// runs it never ran.
	"backup_plans": {},
	"backup_runs":  {},
	// instance_holds (automations an instance restore left stopped) and
	// backup_settings (the recovery-kit switch, Track C's limits) are this
	// instance's runtime and configuration. They never ride a workspace
	// bundle. An INSTANCE bundle is the whole database file, so both are in
	// it byte for byte; `crewship recover` then rewrites instance_holds with
	// fresh holds and keeps backup_settings as the source had it.
	"instance_holds":  {},
	"backup_settings": {},
	// environment_blobs / bundle_environment_refs are the environment
	// store's reference counts (Track E): which local bundle files need
	// which image blobs in <backups dir>/environments. Facts about THIS
	// instance's backup directory, meaningless anywhere else.
	"environment_blobs":       {},
	"bundle_environment_refs": {},
	// Track C2: backup keys (public halves), incidents, off-site
	// destinations (the secret is a vault envelope) and the verified copies
	// made there. The instance's own backup configuration and history — a
	// workspace bundle carrying them would hand the target keys, alerts and
	// buckets it never set up.
	"backup_recipients":             {},
	"backup_incidents":              {},
	"backup_offsite_destinations":   {},
	"backup_copies":                 {},
	"resource_cleanup_status":       {}, // source-installation observations, not portable workspace state or target cleanup authority
	"resource_cleanup_mounts":       {}, // source-container mount references retained locally; must never authorize cleanup on a restored instance
	"resource_cleanup_scans":        {}, // source-installation scan freshness; a restored copy has not scanned anything
	"resource_cleanup_installation": {}, // per-database identity nonce; importing it would hand the target the source's cleanup authority
	"resource_retention_images":     {}, // this installation's view of how long each daemon-local cache image has gone unused
	// keeper_aux_settings moved to BackupTableIntent (IntentExcludeOperational)
	// in #1554: its new credential_id FK makes the reverse-FK walk discover it,
	// and a discovered table must be classified there, not here. Same verdict —
	// instance-global evaluator wiring, never exported.
	// IDs of clients whose data was erased on THIS installation. A restore reads
	// it from the target (withoutErasedClients) so that an older bundle does not
	// bring them back. In a bundle it would make another installation refuse
	// clients nobody erased there.
	"artifact_client_erasures": {},
	"feature_flags":            {}, // global flag defaults (per-ws feature_flag_overrides IS backed up)
	"scheduler_leader":         {}, // leader-election lease
	"pipeline_run_idempotency": {}, // dispatch dedup keys, runtime
	"pipeline_signal_waits":    {}, // in-flight signal waits, runtime

	// ── MCP tool registry & call log. Instance-level tool wiring + telemetry.
	//    (Per-workspace MCP servers ARE backed up: workspace_mcp_servers /
	//    crew_mcp_servers / agent_mcp_bindings.)
	"mcp_registry_servers": {},
	"mcp_tool_bindings":    {},
	"mcp_tool_calls":       {}, // call telemetry

	// ── Inter-agent runtime history. These carry workspace/crew/agent scope but
	//    are the instance's live comms / governance LOG, not authored user
	//    content, and have never ridden bundles (kept instance-local like
	//    audit_logs). If a product decision makes any of these portable, move it
	//    to BackupTableIntent (IntentInclude) + BackupTables + a workspaceFilterSQL
	//    scope — do not leave it half-wired.
	"conversation_messages": {}, // agent transcript log (session_id / agent_id)
	"crew_messages":         {}, // cross-crew message delivery log
	"peer_conversations":    {}, // sidecar peer Q&A history
	"escalations":           {}, // keeper escalation history
	"crew_audit_log":        {}, // crew action audit trail (operational)
}

// IncludedTables returns the names of tables the bundle should
// include, derived from BackupTableIntent. Sorted alphabetically
// — map iteration order is nondeterministic so the explicit sort
// pins the contract callers rely on (drift-detection test fixtures
// compare ordered slices). Runtime ordering for FK-safe INSERT is
// computed elsewhere via DiscoverScopedTables.
func IncludedTables() []string {
	out := make([]string, 0, len(BackupTableIntent))
	for name, intent := range BackupTableIntent {
		if intent == IntentInclude {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
