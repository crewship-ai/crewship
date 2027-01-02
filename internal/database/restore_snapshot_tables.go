package database

import (
	"regexp"
	"slices"
	"strings"
)

// What restoring a snapshot does about a table.
const (
	// The comparison reads it; see accessKinds, compareSecrets and compareAdmins.
	tableCompared = "compared"
	// The restored copy gets it emptied, or keeps only what is proven unchanged.
	tableCleared = "cleared by the restore"
	// Its rows let nobody in and stop nobody.
	tableNoAccess = "gives no access"
	// Something could come back with it, and the restore does not stop for it.
	tableLimit = "known limit"
)

type tableClass struct{ class, reason string }

// clearedSignIns are the tables that a restored copy gets empty: whoever was
// signed in, or was just connecting an account, starts again.
const clearedSignIns = "user_sessions browser_sign_ins sessions artifact_client_sessions oauth_states provider_device_logins"

// upgradeOnlyTables are there only while an upgrade is not finished.
const upgradeOnlyTables = "_rc5_choices_v1"

// snapshotTables says for every table of the schema what a restored snapshot
// means for access. A migration that adds a table has to put it here.
func snapshotTables() map[string]tableClass {
	tables := map[string]tableClass{}
	add := func(class, reason, names string) {
		for _, name := range strings.Fields(names) {
			if _, twice := tables[name]; twice {
				panic("table is classified twice: " + name)
			}
			tables[name] = tableClass{class, reason}
		}
	}
	for _, kind := range accessKinds() {
		tables[kind.table] = tableClass{tableCompared, ""}
	}
	add(tableCompared, "the crews are a part of the credential", "credential_crews")
	add(tableCleared, "everybody signs in again, and a connection that was being made starts over", clearedSignIns)
	add(tableCleared, "only tokens that are the same now are kept", "cli_tokens")
	add(tableCleared, "the restored copy gets a new identity", "document_database_identity")

	add(tableCleared, "a consent to one message or one run, the files of that message and the rights of the run. A consent has no expiry before a run takes it, so an old one could be used once more", clearedConsents+" "+clearedRights)
	add(tableCleared, "joined with the holds that are set now, so nothing on hold starts", "instance_holds")
	add(tableCleared, "work that an older server starts by itself. It is ended in the copy, or waits until its author sends it again", `
		assignments chat_ask_followups chat_credential_waits chat_queued_messages crew_network_request_runs issue_executions issue_mutation_outbox mission_comment_mentions mission_tasks
		missions pipeline_runs pipeline_signal_waits workspace_conversation_agent_jobs`)
	add(tableCleared, "a private workflow that was not finished ends, and the rights it was accepted with are revoked. Rows of other runs stay: they end when the server stops, and a run needs a token that was made for it", "access_attempts restricted_workflow_jobs")
	add(tableCleared, "work behind the hold on the queue. What was cancelled, done or started since the snapshot ends; the rest waits for an administrator and then runs with the rights its author has", "pending_runs work_attempts work_events work_items")
	add(tableCleared, "a record of what was sent. One that was sent or dropped since the snapshot is not sent again", "notification_deliveries")
	add(tableLimit, "belongs to one run of an agent. The runs end when the server stops, and a run needs a token that was made for it; a permission withdrawn from such a run comes back with its row", `
		access_attempt_outcomes access_context access_context_delegations access_context_dependencies access_files attempt_project_inputs
		restricted_cost_reservations restricted_launches restricted_native_sessions restricted_preflight_reservations restricted_provider_bindings
		restricted_workflow_attempt_roots restricted_workflow_delegate_slots restricted_workflow_provider_policies restricted_workflow_recipe_bindings`)
	add(tableLimit, "work behind the hold on the queue, and the records of work. It can be done once more after an administrator resumes it, with the rights its author has then", `
		captain_chats chat_rerun_requests chat_start_requests craft_agent_requests issue_agent_sessions issue_work pipeline_run_step_outputs
		pipeline_step_executions run_failure_notice_outbox run_failure_notice_state session_mailbox
		workspace_conversation_continuations workspace_conversation_outbox gridcraft_outbox external_operations`)
	add(tableLimit, "a question that a person has to answer. One answered since the snapshot waits again, and nothing goes on without a new answer", `
		approvals_queue escalations chat_issue_proposals chat_proposal_operations mission_proposals memory_proposals onboarding_proposals document_proposals
		craft_native_proposals artifact_entry_proposals page_question_holds`)
	add(tableLimit, "who may not approve a credential request, and who set up what started a run. It comes back together with the request, the run or the schedule it belongs to", "credential_request_origins credential_request_exclusions trigger_authors run_trigger_authors")
	add(tableLimit, "content. What was deleted since the snapshot is back, for those who may read the place it belongs to", `
		artifact_chat_refs artifact_client_answers artifact_client_messages artifact_client_release_drawings artifact_design_documents artifact_drawings
		artifact_entry_approved artifact_entry_approved_photos artifact_entry_photos artifact_file_blobs artifact_library_pin_files artifact_library_pins
		artifact_project_comment_replies artifact_project_comment_tasks artifact_project_comments artifact_project_origins artifact_version_blobs artifact_version_files
		artifact_version_heads artifact_versions artifact_data_runs
		chat_branches chat_context_summaries chat_entity_refs chat_memory_saves content_previews conversation_messages peer_conversations crew_messages
		craft_native_documents craft_agent_message_documents crew_file_trash document_checkpoints document_comments document_creations document_updates documents
		gridcraft_heads gridcraft_revisions mooring_collab_artifact_edits mooring_collab_changes mooring_collab_checkpoints mooring_collab_documents
		mooring_collab_target_versions mooring_collab_tasks mooring_documents slides_heads slides_object_ids slides_revisions
		inbox_items memory_mutations memory_relations memory_revisions memory_versions user_model_provenance user_models peer_cards
		mission_code_links mission_relations page_panel_data page_versions page_project_builds page_project_drafts page_project_publications page_project_revisions
		project_file_blobs project_file_versions project_files projects milestones workspace_files workspace_conversation_messages
		pipeline_drafts pipeline_run_artifacts pipeline_routine_state plans`)
	add(tableLimit, "a definition that people or agents use. An older version of it comes back; who may use it, and which versions are approved, is compared", `
		pipeline_versions routine_step_overrides routine_templates crew_templates workflow_templates skills agent_config_history environment_revisions bundle_environment_refs environment_blobs`)
	add(tableLimit, "marks that somebody was removed or a grant ended, so that an older copy cannot bring it back. The removal itself is compared, so the restore stops before it could undo one", `
		workspace_member_removals workspace_member_retired_ids page_grant_retired_issuances page_project_withdrawals artifact_client_erasures`)
	add(tableLimit, "generations of rights for open editors. Everybody has to open them again, and the grants are compared", `
		mooring_authority_generations mooring_page_grant_generations`)
	add(tableLimit, "an editor that was open. It ends with the sign-in or with the server that opened it", `
		mooring_edit_leases mooring_edit_lease_requests mooring_edit_lease_workspaces mooring_intents`)
	add(tableLimit, "switches of the product. They say what is offered, not to whom", `
		feature_flags feature_flag_overrides craft_application_settings instance_page_limits`)
	add(tableLimit, "limits on use, not access. An older limit can be higher", `
		budget_limits rate_limit_overrides subscriptions artifact_storage_global artifact_storage_workspaces artifact_storage_pages`)
	add(tableCleared, "how long data is kept. The copy gets the longer time of today and of the snapshot, because an older server deletes by it as soon as it starts", "retention_settings")
	add(tableLimit, "settings of the instance backup. Its plans, keys and destinations are compared", `
		backup_settings`)
	add(tableCleared, "a backup plan that was switched off, deleted or changed is switched off, and a backup in progress ends", "backup_plans backup_runs")
	add(tableLimit, "the model that Keeper asks for help. The credential itself is compared", "keeper_aux_settings")
	add(tableCleared, "a service that was stopped, removed or changed on either side stays stopped", "service_runtime_intents")

	add(tableNoAccess, "records of what happened", `
		agent_inbox_receipts agent_inbox_run_sources agent_operations agent_run_ends agent_runs_archive audit_logs backup_catalog backup_copies backup_incidents
		backup_restore_origins chat_run_audits chat_send_acceptances chat_sheet_apply_audits cli_token_uses cost_ledger craft_native_import_losses
		craft_native_retired_attempts craft_realtime_attempts craft_version_ops craft_version_signature_breaks craft_version_undos craft_workbook_migrations
		crew_audit_log crew_file_events document_receipts eval_runs execution_origins gate_reward_history gdpr_actions gridcraft_audit gridcraft_operations
		instance_audit_logs instance_audit_notice_deliveries journal_chain_checkpoints journal_embeddings journal_entries journal_entries_archived journal_entry_priorities
		journal_replay_receipts keeper_request_events mcp_tool_calls memory_health_snapshots message_feedback message_reactions mission_activity
		mooring_collab_audit mooring_collab_operations mooring_collab_target_effects mooring_receipts page_panel_alerts peer_card_audit
		pipeline_run_idempotency pipeline_signal_deliveries rc5_upgrade_report restore_reports routine_step_effects routine_test_results routine_webhook_receipts
		sheet_recalculations skill_invocations skill_reviews slides_receipts webhook_deliveries workspace_conversation_activity
		crew_network_request_feedback provider_login_availability provider_login_refresh`)
	add(tableNoAccess, "proves which account a provider login belongs to; it is not used to sign in", "codex_login_proofs")
	add(tableNoAccess, "what the upgrade did with chats that adding a person had closed. The restored copy keeps it when the record is exact", `
		private_artifact_chat_repairs private_artifact_chat_repair_people private_artifact_chat_repair_runs`)
	add(tableNoAccess, "which accounts the upgrade suspended or listed. The suspended ones stay suspended in the restored copy", "account_access_reviews")
	add(tableNoAccess, "names the preset that somebody chose; the rights it wrote are compared", "access_preset_selections crew_access_preset_selections")
	add(tableNoAccess, "keeps two writers apart", `
		backup_locks document_writer_fence gridcraft_writer_fence mooring_delivery_barriers mooring_delivery_gates mooring_session_writer_fence scheduler_leader
		service_backup_fences service_operation_leases slides_writer_fence artifact_storage_reservations`)
	add(tableNoAccess, "what one person sees or prefers", `
		agent_user_preferences chat_read_cursors inbox_item_reads saved_views user_notification_prefs user_preferences`)
	add(tableNoAccess, "order, names and labels", `
		artifact_addresses agent_slug_reservations issue_counters labels mission_labels notification_templates pipeline_tags routine_folder_members
		routine_folders run_tags workflow_states workspace_conversation_direct_pairs mcp_registry_servers demo_release_samples`)
	add(tableNoAccess, "state of the server and of its cleanup", `
		agent_session_checkpoints agent_status checkpoints credential_file_cleanups host_resource_samples instance_config resource_cleanup_installation
		resource_cleanup_mounts resource_cleanup_scans resource_cleanup_status resource_retention_images sheet_calculation_confirmations`)
	add(tableNoAccess, "the search index of another table", `
		conversation_messages_fts conversation_messages_fts_config conversation_messages_fts_data conversation_messages_fts_docsize conversation_messages_fts_idx
		journal_entries_fts journal_entries_fts_config journal_entries_fts_data journal_entries_fts_docsize journal_entries_fts_idx`)
	add(tableNoAccess, "what the upgrade from rc.5 reads before its first step and removes in its last one. A copy of rows that are compared", upgradeOnlyTables)
	add(tableNoAccess, "belongs to the database itself", "_migrations _upgrade_attempts "+sqliteTables)
	return tables
}

// soundsLikeAccess finds columns that could hold a secret or decide access.
var soundsLikeAccess = regexp.MustCompile(`encrypted|(^|_)enc$|token|hash|sha256|(^|_)key(_|$)|secret|password|role|visib|enabled|revoked|expire|approv|scope|allow|grant|private|public|authority|credential|suspend|access|owner|policy|consent|retired|deleted|archived|withdrawn|_off(_|$)|status|state$|_mode$|level`)

// columnsLeftOut are the columns of compared tables that sound like access and
// are not compared, with the reason.
var columnsLeftOut = leftOut(map[string]string{
	"who did it, not who may": `
		attachments.owner_type artifact_client_releases.approved_by_user_id artifact_client_releases.approved_at artifact_client_releases.public_at
		artifact_content_consents.granted_by_user_id artifact_content_consents.granted_at credentials.approved_by_user_id credentials.approved_at
		crew_network_requests.approved_by crew_network_requests.approved_role crew_network_requests.approved_grant crew_network_requests.approved_at
		crew_network_requests.approved_source notification_channel_agents.granted_by page_grants.granted_by_user_id page_grants.granted_at
		routine_http_credential_approvals.approved_by routine_http_credential_approvals.approved_at routine_version_approvals.approved_by routine_version_approvals.approved_at workspace_invitations.approved_by
		waitpoint_trust_grants.granted_by_user_id waitpoint_trust_grants.granted_at waitpoint_trust_grants.prior_approvals waitpoint_trust_grants.revoked_by_user_id
		port_exposures.revoked_reason users.suspended_reason agents.webhook_secret_set_by_user_id agents.webhook_secret_set_by_member_id
		agents.webhook_secret_set_at`,
	"a counter that ends what was open before": `
		chats.authority_generation chats.authority_revision crew_connections.access_version crew_network_requests.policy_revision
		crews.network_policy_revision users.authority_revision workspace_members.access_revision workspaces.authority_revision
		pipelines.publication_revision`,
	"the hash of content or of settings": `
		agents.avatar_svg_hash agents.schedule_set_config_sha256 agents.webhook_secret_set_config_sha256 attachments.sha256
		attachments.storage_key attachments.legacy_output_key chat_attachment_documents.source_sha256 crew_shared_documents.source_sha256
		craft_agent_created_documents.params_sha256 crews.config_hash pipeline_schedules.creator_setup_sha256 pipeline_waitpoints.answer_operation_key
		pipeline_waitpoints.answer_operation_hash`,
	"which version is live; the approvals of versions are compared": `
		pipelines.definition_hash pipelines.publication_authority_fingerprint pipelines.publication_last_withdrawn_at routine_http_credential_approvals.definition_hash`,
	"how the last use ended or how far it got": `
		agents.status agents.expired_at attachments.state backup_destinations.last_test_status
		chat_attachment_documents.state chats.status crew_shared_documents.state crews.network_apply_state
		pipeline_schedules.last_status pipeline_schedules.last_wake_status pipeline_schedules.catchup_policy pipeline_webhooks.last_status
		pipelines.last_invocation_status scheduled_jobs.last_status artifact_data_documents.client_state`,
	"tokens that a sign-in with the service brings; the server signs nobody in with them": `
		accounts.refresh_token accounts.access_token accounts.expires_at accounts.token_type
		accounts.scope accounts.id_token accounts.session_state`,
	"follows the stored value, which is compared": `
		credentials.token_expires_at credentials.oauth_token_expires_at`,
	"sign-ins from before it are removed by the restore anyway": `
		users.access_revoked_at`,
	"decides whom a row is about, and is printed": `
		credential_audit.credential_id keeper_requests.credential_id`,
	"how an agent works, not what it reaches": `
		agents.role_title agents.max_tokens agents.memory_enabled agents.lead_mode
		agents.self_learning_enabled keeper_runtime_settings.judge_prompt_budget_tokens`,
	"a default for what is added later": `
		credential_folders.default_security_level artifact_client_recipients.next_expires_at`,
	"how long records are kept; the copy gets the longer time": `
		workspaces.credential_audit_retention_days workspaces.approvals_retention_days`,
})

func leftOut(reasons map[string]string) map[string]string {
	columns := map[string]string{}
	for reason, names := range reasons {
		for _, name := range strings.Fields(names) {
			columns[name] = reason
		}
	}
	return columns
}

// AccessTables are the tables that say who may do what. Everything that brings
// rows from elsewhere has to decide about each of them.
func AccessTables() []string {
	var out []string
	for name, table := range snapshotTables() {
		if table.class == tableCompared {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}
