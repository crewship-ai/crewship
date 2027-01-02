package backup

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// exportColumns are the columns a workspace or crew backup writes, table by
// table. A column that is not here is not written, so a new one stays out of
// backups until somebody decides about it: list it here, or in notExported with
// the reason. TestEveryColumnIsExportedOrRefused fails until then.
//
// A full instance backup copies the database file and does not use this.
var exportColumns = func() map[string][]string {
	out := make(map[string][]string, len(exportColumnNames))
	for table, names := range exportColumnNames {
		out[table] = strings.Fields(names)
	}
	return out
}()

// notExported are columns that a workspace or crew backup leaves out.
var notExported = map[string]map[string]string{
	"users": {
		"hashed_password":       "a password",
		"email_verified":        "how this person signs in here, not who they are",
		"onboarding_completed":  "how this person signs in here, not who they are",
		"failed_login_count":    "how this person signs in here, not who they are",
		"locked_until":          "how this person signs in here, not who they are",
		"last_failed_login_at":  "how this person signs in here, not who they are",
		"onboarding_skipped_at": "how this person signs in here, not who they are",
		"instance_role":         "authority over this server only",
		"suspended_reason":      "how this person signs in here, not who they are",
		"access_revoked_at":     "how this person signs in here, not who they are",
		"authority_revision":    "how this person signs in here, not who they are",
	},
	"page_public_tokens": {
		"password_hash": "a password; the link is revoked by a restore, so nothing needs it",
	},
	"workspace_invitations": {
		"approved_at": "an instance administrator of this server approves an invitation",
		"approved_by": "an instance administrator of this server approves an invitation",
	},
	"journal_entries": {
		"run_id": "SQLite computes it",
	},
}

// exportColumnList is the SELECT list for table: the listed columns that this
// database has.
func exportColumnList(ctx context.Context, tx *sql.Tx, table string) (string, error) {
	listed := exportColumns[table]
	if len(listed) == 0 {
		return "", fmt.Errorf("backup: no columns of %s are listed for export", table)
	}
	present, err := tableColumns(ctx, tx, table)
	if err != nil {
		return "", fmt.Errorf("backup: columns of %s: %w", table, err)
	}
	var names []string
	for _, column := range listed {
		if present[column] {
			names = append(names, quoteIdent(column))
		}
	}
	if len(names) == 0 {
		return "", fmt.Errorf("backup: %s has none of the columns listed for export", table)
	}
	return strings.Join(slices.Compact(names), ", "), nil
}

var exportColumnNames = map[string]string{
	"access_grants": "id member_id resource_kind agent_id project_id routine_id operation created_by created_at crew_id",
	"access_preset_selections": `id workspace_id member_id resource_kind project_id routine_id preset_id preset_version level definition_hash managed_operations selected_by
		selected_at`,
	"agent_approval_owners": "id workspace_id agent_id user_id set_by_user_id set_at ended_by_user_id ended_at",
	"agent_config_history":  "id agent_id changed_by version changes snapshot created_at",
	"agent_credentials":     "id agent_id credential_id env_var_name priority created_at mount_type expires_at lease_source lease_issued_at lease_request_id",
	"agent_mcp_bindings": `id agent_id mcp_server_id mcp_server_scope credential_id cred_type cred_header enabled config_override_json created_at env_var_name
		credential_approved_by`,
	"agent_operations": `id workspace_id operation_key request_hash actor_type actor_id run_id human_authority provenance kind verb entity_id entity_revision
		entity_aggregate_revision access_snapshot status result source_proposal_id source_proposal_version created_at`,
	"agent_session_checkpoints": "id workspace_id session_id run_id seq_at_write checkpoint_json created_at",
	"agent_skills":              "id agent_id skill_id config enabled created_at",
	"agent_slug_reservations":   "crew_id slug workspace_id agent_id reason created_at",
	"agent_user_preferences":    "id workspace_id agent_id user_id feedback_id source_revision revision chat_id message_id reason value attempts retry_after status updated_at",
	"agents": `id crew_id workspace_id name slug description role_title agent_role status cli_adapter llm_provider llm_model system_prompt_legacy temperature
		max_tokens timeout_seconds tool_profile memory_enabled memory_revision webhook_secret created_at updated_at deleted_at delegation_timeout_s max_delegation_depth
		max_parallel_delegates memory_config lead_mode avatar_seed avatar_style cli_tools schedule_cron schedule_prompt schedule_enabled schedule_last_run
		schedule_next_run mcp_config_json created_by_user_id ephemeral expires_at expired_at parent_lead_id hire_reason self_learning_enabled
		self_learning_set_by_user_id self_learning_set_at self_learning_reason webhook_require_timestamp avatar_svg avatar_svg_hash suggested_prompts
		ask_forms restricted_execution_profile previous_webhook_secret previous_webhook_secret_expires_at schedule_set_by_user_id schedule_set_by_member_id
		schedule_set_at schedule_set_config_sha256 persona_revision webhook_secret_set_by_user_id webhook_secret_set_by_member_id webhook_secret_set_at
		webhook_secret_set_config_sha256`,
	"approvals_queue": `id workspace_id crew_id agent_id mission_id requested_by kind reason payload status decided_by decided_at decision_comment timeout_at created_at
		routine_version answer_operation_key answer_operation_hash`,
	"artifact_addresses":       "name workspace_id page_id is_current released_at created_at",
	"artifact_client_answers":  "id workspace_id page_id recipient_id member_user_id form_id revision draft_json draft_saved_at sent_json sent_questions sent_version sent_at sent_key",
	"artifact_client_messages": "id workspace_id page_id recipient_id author_kind author_user_id body created_at",
	"artifact_client_recipients": `id workspace_id page_id name email token_hash next_token_hash next_expires_at code_hash ttl_days expires_at revoked_at answers_closed_at
		issued_by_user_id created_at link_issued_at last_seen_at`,
	"artifact_client_release_drawings": "page_id workspace_id release path sha256 pages missing_json unchecked content",
	"artifact_client_releases":         "page_id workspace_id release version view_json forms_json files_json approved_by_user_id approved_at public_id public_at public_without_json",
	"artifact_data_collections":        "workspace_id page_id name version_floor hidden_from_clients waits_as_whole",
	"artifact_data_documents":          "workspace_id page_id collection id version value_json updated_by updated_at awaits_show shown_at shown_by_user_id client_state",
	"artifact_data_runs": `workspace_id page_id collection id idempotency_key state started_by started_at code_version start_generation written_generation finished_at
		finished_by end_generation failure_reason`,
	"artifact_design_documents":      "workspace_id page_id state revision saved_revision updated_by updated_at",
	"artifact_entry_approved":        "workspace_id page_id collection document_id value_json by_agent",
	"artifact_entry_approved_photos": "workspace_id page_id collection document_id position sha256 width height small_sha256 small_width small_height media_type alt",
	"artifact_entry_photos": `workspace_id page_id collection document_id position sha256 width height small_sha256 small_width small_height media_type alt added_by added_at
		source_sha256`,
	"artifact_entry_proposals": `id workspace_id page_id collection document_id kind version value_json base_sha256 sha256 width height small_sha256 small_width small_height
		media_type alt agent_id run_id chat_id human_user_id proposed_at`,
	"artifact_file_blobs":              "workspace_id page_id sha256 size_bytes",
	"artifact_library_pin_files":       "workspace_id page_id path media_type status content size sha256 family weight style licence",
	"artifact_library_pins":            "workspace_id page_id library_page_id library_version library_name content sha256 copied_by copied_at",
	"artifact_library_publications":    "workspace_id page_id version published_by published_at",
	"artifact_project_comment_replies": "id comment_id needs_clarification version text author created_at",
	"artifact_project_comment_tasks":   "id comment_id workspace_id page_id base_version status active_run_id created_at",
	"artifact_project_comments":        "id workspace_id page_id version path selector quote text author task_id created_at",
	"artifact_project_origins":         "page_id workspace_id human_user_id chat_id agent_id message_id created_at",
	"artifact_version_blobs":           "workspace_id page_id hash content",
	"artifact_version_files":           "workspace_id page_id version path sha256 media_type source_crew_id source_path source_user_id",
	"artifact_version_heads":           "workspace_id page_id content_type latest_version shared_version",
	"artifact_versions":                "workspace_id page_id version manifest_json message actor created_at restored_from",
	"assignments": `id workspace_id chat_id assigned_by_id assigned_to_id task status started_at finished_at result_summary error_message group_id created_at queued_at
		running_at depth parent_assignment_id chain_origin parent_run_id mission_id cancel_requested_at cancel_reason author_agent_id created_by_user_id
		lead_planning queued_reason session_id request_run_id request_key request_hash lease_owner lease_expires_at context_pack_compaction context_pack_tokens outcome exec_id exec_container_id
		hard_stop_at hard_stop_result issue_brief_revision issue_execution_id chat_origin_id work_projected_at work_projection_attempted_at
		work_inbox_projected_at`,
	"attachments": `id workspace_id owner_type mission_id comment_id chat_id filename content_type size_bytes sha256 storage_key uploaded_by_user_id uploaded_by_agent_id
		created_at state shared_crew_id storage legacy_output_key`,
	"automations": `id workspace_id name enabled event_type matcher_json action_kind action_config_json debounce_seconds max_per_hour created_by created_at updated_at
		deleted_at`,
	"backup_destinations": `id workspace_id name kind bucket region endpoint path_style prefix access_key_ref secret_key_ref local_path enabled last_tested_at last_test_status
		last_test_error created_at updated_at`,
	"budget_limits":             "id workspace_id scope_kind scope_id window limit_usd mode enabled created_at updated_at",
	"captain_chats":             "id workspace_id user_id messages_json created_at updated_at",
	"chat_attachment_documents": "page_id workspace_id chat_id attachment_id source_sha256 application state created_by created_at ready_at shared_at",
	"chat_branches":             "id chat_id message_id parent_id branch_index created_at",
	"chat_entity_refs":          "chat_seq event_id chat_id operation_id run_id trigger_message_id created_at",
	"chat_issue_proposals":      "id workspace_id chat_id agent_id run_id trigger_message_id trigger_type version status title items expires_at outcome operation_id event_id created_at",
	"chat_participants":         "chat_id user_id role joined_at",
	"chat_proposal_operations":  "id workspace_id actor_type actor_id operation_key request_hash verb run_id proposal_id result",
	"chat_read_cursors":         "user_id chat_id last_read_at",
	"chats": `id agent_id workspace_id created_by title mode status message_count jsonl_path started_at ended_at created_at updated_at origin visibility
		last_activity_at pipeline_run_id pipeline_step_id authority_generation authority_revision private_artifact_author_user_id client_text_read_at`,
	"checkpoints":       "id workspace_id crew_id mission_id label journal_cursor state_snapshot fork_of created_by created_at",
	"composio_settings": "workspace_id encrypted_api_key base_url label created_by created_at updated_at default_user_id default_mcp_server_id managed_credential_id",
	"cost_ledger": `id workspace_id crew_id agent_id mission_id ts provider model input_tokens output_tokens cached_input_tokens cache_creation_tokens cost_usd tags
		billing_mode quota_remaining_pct quota_window subscription_plan rate_input_per_m rate_output_per_m rate_cached_in_per_m rate_cache_write_per_m
		cost_confidence credential_id`,
	"craft_agent_created_documents": "page_id workspace_id run_id request_id params_sha256 application state edits_off_at created_at ready_at",
	"craft_native_documents":        "page_id workspace_id application_id engine_revision engine_sha256 editor_bundle",
	"craft_native_import_losses":    "page_id workspace_id record_json created_at",
	"craft_native_proposals": `id page_id workspace_id application_id engine_pin author_actor_id request_id base_version summary content_hash content state decided_by result_version
		created_at decided_at`,
	"craft_version_ops": `workspace_id page_id version base_version actor_kind actor_id actor_name operation_id engine_pin calculate replayable ops inverse digest created_at
		chat_id run_id`,
	"craft_version_signature_breaks": "workspace_id page_id version created_at",
	"craft_version_undos":            "workspace_id page_id operation_id version skipped user_id created_at restored",
	"craft_workbook_migrations":      "page_id workspace_id source_version source_hash workbook_version engine_revision engine_sha256 editor_bundle",
	"credential_audit":               "id credential_id event_type agent_id ip_address metadata_json occurred_at workspace_id",
	"credential_bindings": `id workspace_id credential_id scope crew_id agent_id slot created_by created_at updated_at bedrock_model inherited_from_binding_id
		bedrock_model_overridden`,
	"credential_crews":     "credential_id crew_id created_at",
	"credential_fields":    "credential_id key value encrypted_value is_secret ordinal created_at updated_at",
	"credential_folders":   "id workspace_id parent_id name description reveal_policy remind_after_days default_security_level min_security_level created_by created_at updated_at",
	"credential_rotations": "id credential_id old_value grace_seconds rotated_at expires_at rotated_by status",
	"credentials": `id workspace_id crew_id name description encrypted_value scope type provider status encrypted_refresh_token token_expires_at account_label
		account_email last_checked_at last_error created_at updated_at deleted_at security_level keeper_crew_id oauth_client_id oauth_client_secret_enc
		oauth_auth_url oauth_token_url oauth_scopes oauth_refresh_token_enc oauth_token_expires_at last_used_at last_used_ips tags username
		created_by_actor_type created_by_actor_id provisioned_for_service approved_by_user_id approved_at sensitivity oauth_resource oauth_issuer handle_only
		folder_id created_by allowed_hosts agent_delivery agent_delivery_reason agent_delivery_by agent_delivery_at value_shape`,
	"crew_access_preset_selections": "id workspace_id member_id resource_kind crew_id preset_id preset_version level definition_hash managed_operations selected_by selected_at",
	"crew_connections":              "id workspace_id from_crew_id to_crew_id direction status created_at updated_at forward_file_access reverse_file_access access_version",
	"crew_file_events":              "id workspace_id crew_id action path to_path actor_user_id source idempotency_key status response created_at",
	"crew_file_grants":              "id workspace_id crew_id user_id storage_key level created_by created_at expires_at",
	"crew_file_trash":               "id workspace_id crew_id original_path trash_path name is_dir size deleted_by deleted_at",
	"crew_mcp_servers": `id crew_id workspace_mcp_server_id name display_name transport endpoint command args_json env_json config_json icon enabled deleted_at created_at
		updated_at connector_id default_access`,
	"crew_members":                  "id crew_id user_id created_at role",
	"crew_network_request_feedback": "request_id chat_id user_id reason updated_at",
	"crew_network_requests": `id crew_id host port attempts state created_at last_requested_at approved_by approved_role approved_grant client_reported_surface approved_at
		policy_revision approved_source`,
	"crew_shared_documents": "page_id workspace_id crew_id attachment_id source_sha256 application state created_by created_at ready_at",
	"crew_templates":        "id name slug description icon color category agents_json is_builtin created_at updated_at workspace_id",
	"crews": `id workspace_id name slug description color icon created_at updated_at deleted_at container_ttl_hours container_memory_mb container_cpus avatar_style
		network_mode allowed_domains mcp_config_json escalation_config issue_prefix runtime_image devcontainer_config mise_config cached_image config_hash
		cached_requirements max_concurrent_agents services_json autonomy_level behavior_mode autonomy_set_by_user_id autonomy_set_at autonomy_reason
		max_ephemeral_agents allow_private_endpoints resolved_features kind whole_run_approval last_selected_image previous_image allow_codex_outer_sandbox
		network_runtime_domains network_apply_state network_apply_error network_policy_revision network_recycle_required`,
	"demo_release_samples": "workspace_id scenario version approval_id state",
	"document_checkpoints": "workspace_id page_id id rev schema_version snapshot projection actor created_at",
	"document_comments":    "workspace_id page_id id parent_id body anchor_json actor rev version resolved created_at",
	"document_creations":   "page_id workspace_id run_id agent_id human_user_id source_chat_id submission_id mutation_id request_digest revision created_at",
	"document_proposals": `workspace_id page_id id run_id actor target ancestors schema_version generation base_rev base_hash proposed_hash text base_json proposed_json status
		decided_by decision_id decided_at accepted_rev created_at`,
	"document_receipts":     "workspace_id page_id id digest fingerprint rev epoch actor kind created_at",
	"document_updates":      "workspace_id page_id rev payload",
	"documents":             "workspace_id page_id schema_version head_rev epoch generation snapshot snapshot_rev projection writer owner lease_until content_generation",
	"environment_revisions": "id workspace_id crew_id definition_hash build_hash image_id toolchain_json created_at",
	"eval_runs": `id workspace_id kind mission_id baseline_mission_id candidate_mission_id status result seed signature total_tokens total_cost_usd regressed created_by
		created_at completed_at routine_slug pipeline_run_id trace_id sample_rate`,
	"execution_origins":      "id workspace_id root_run_id chat_id trigger_message_id human_authority created_at",
	"feature_flag_overrides": "id flag_id workspace_id enabled created_at",
	"gate_reward_history":    "id workspace_id tool_name args_hash outcome decided_by decided_at request_id",
	"gdpr_actions":           "id workspace_id data_subject_id actor_user_id action scope_json initiated_at completed_at status error reason",
	"gridcraft_audit":        "page_id rev authority_id mutation_id mandate_id base_rev receipt command kind writer result_hash",
	"gridcraft_heads":        "page_id workspace_id schema_version head_rev generation snapshot",
	"gridcraft_operations":   "workspace_id page_id authority_id mutation_id payload_hash state token lease_until receipt",
	"gridcraft_outbox":       "page_id rev state",
	"gridcraft_revisions":    "page_id rev snapshot",
	"hooks_config":           "id workspace_id crew_id event matcher handler_kind handler_config blocking enabled created_by created_at updated_at host_authorization",
	"inbox_item_reads":       "inbox_item_id user_id read_at",
	"inbox_items": `id workspace_id kind source_id target_user_id target_role title body_md sender_type sender_id sender_name state priority blocking payload_json
		thread_key attention_class actions_json read_at read_by_user_id resolved_at resolved_by_user_id resolved_action created_at updated_at data_subject_id`,
	"issue_agent_sessions": "id workspace_id mission_id agent_id state last_consumed_seq active_run_id agent_version last_activity_at created_at updated_at",
	"issue_counters":       "workspace_id prefix next_number",
	"issue_executions":     "id mission_id work_revision brief_revision attempt stage reviewer_agent_id review_task_id verdict review_note routine_run_id created_at updated_at delegation_depth delegated_by_agent_id delegated_chat_id delegated_parent_id",
	"issue_mutation_outbox": `id workspace_id mission_id comment_id kind payload state lease_token lease_expires_at attempts max_attempts failed_at failure_code next_attempt_at
		last_error created_at completed_at`,
	"issue_work":                "mission_id mode worker_user_id revision note updated_at brief_revision client_review_required submitted_brief_revision",
	"journal_chain_checkpoints": "id workspace_id created_at removed_json mac chain_key_id chain_mac_version",
	"journal_entries": `id workspace_id crew_id agent_id mission_id ts entry_type severity actor_type actor_id summary payload refs trace_id span_id expires_at priority seq
		prev_hash entry_hash priority_at_emit chain_key_id chain_mac_version`,
	"journal_entry_priorities": "id entry_id workspace_id seq previous_priority priority reason set_by set_at",
	"keeper_governance_settings": `workspace_id enabled security_contact_user_id deny_notify_min_risk updated_by created_at updated_at watch_spec watch_presets gov_model_provider
		gov_model_id gov_model_credential_id require_second_approver auto_lease_seconds behavior_sample_every`,
	"labels":                  "id workspace_id name color label_group created_at",
	"memory_health_snapshots": "id workspace_id crew_id computed_at freshness coverage coherence efficiency reachability overall details",
	"memory_proposals": `id workspace_id crew_id proposal_path status inbox_item_id evidence_json rules_count entries_scanned created_at decided_at decided_by_user_id
		score_json`,
	"memory_relations":  "entry_id related_entry_id relation_kind score created_at",
	"memory_versions":   "id workspace_id path tier sha256 bytes written_at written_by parent_sha payload_ref data_subject_id",
	"message_feedback":  "id workspace_id chat_id message_id trace_id signal reason user_id created_at revision",
	"message_reactions": "id chat_id message_id emoji user_id created_at",
	"milestones":        "id project_id name description target_date status position created_at updated_at",
	"mission_activity":  "id mission_id actor_type actor_id action details created_at workspace_id seq payload_json source_kind source_id",
	"mission_code_links": `id workspace_id mission_id provider host owner repo number kind url title state author source_branch target_branch remote_created_at remote_updated_at
		remote_merged_at remote_closed_at credential_id last_synced_at last_sync_error created_by_user_id created_by_agent_id created_at updated_at`,
	"mission_comment_mentions": `id workspace_id mission_id comment_id agent_id position dispatch_state assignment_id dispatch_detail created_at event_id state claimed_by_run_id
		priority`,
	"mission_comments":  "id mission_id author_type author_id body created_at updated_at chat_origin_id guest_visible guest_project_id",
	"mission_labels":    "mission_id label_id",
	"mission_proposals": "id workspace_id proposed_by_id title description plan status missions_json reviewed_by reviewed_at review_notes created_at updated_at",
	"mission_relations": "id source_id target_id relation_type created_at",
	"mission_tasks": `id mission_id assigned_agent_id title description status task_order depends_on iteration max_iterations result_summary output_path error_message
		assignment_id token_count estimated_cost started_at completed_at duration_ms created_at updated_at complexity token_budget tokens_used
		tool_calls_count tool_calls_budget confidence needs_review handoff_context evaluation_status evaluation_notes retry_count priority labels
		approval_required approval_status approved_by approved_at issue_execution_id completion_assignment_id`,
	"missions": `id workspace_id crew_id lead_agent_id trace_id title description status plan workflow_template total_token_count total_estimated_cost created_at
		updated_at completed_at scope proposal_id total_token_budget complexity pattern number identifier priority assignee_type assignee_id due_date
		sort_order mission_type project_id milestone_id estimate parent_issue_id routine_id routine_inputs_json author_chat_id author_run_id authored_via
		author_agent_id created_by_user_id owner_user_id delegate_agent_id revision aggregate_revision chat_origin_id planning_assignment_id`,
	"mooring_collab_artifact_edits": `page_id workspace_id application_id change_id membership_hash first_revision last_revision host_session_id actor_kind human_user_id agent_id crew_id
		chat_id message_id work_id run_id attempt_number attempt_generation created_at`,
	"mooring_collab_audit":           "id page_id workspace_id kind detail_json",
	"mooring_collab_changes":         "page_id workspace_id change_id membership_hash task_id result_json",
	"mooring_collab_checkpoints":     "page_id workspace_id revision checkpoint_base64 decoded_bytes checkpoint_generation checkpoint_metadata_json",
	"mooring_collab_documents":       "page_id workspace_id application_id revision checkpoint_base64 target_tracking format_profile engine_revision engine_sha256",
	"mooring_collab_operations":      "page_id workspace_id op_id change_id participant_ref fingerprint result_json dependencies_json target_effects_complete",
	"mooring_collab_target_effects":  "page_id workspace_id op_id target_id revision before_revision before_structure_revision content_changed structure_changed created deleted record_json",
	"mooring_collab_target_versions": "page_id workspace_id target_id revision structure_revision deleted",
	"mooring_collab_tasks":           "page_id workspace_id task_id participant_ref allow_partial status",
	"mooring_documents":              "workspace_id page_id app_id rev generation snapshot",
	"mooring_receipts":               "page_id authority_id mutation_id fingerprint receipt snapshot",
	"notification_channel_agents":    "id workspace_id channel_id agent_id granted_by created_at",
	"notification_channels": `id workspace_id type config_json secret_enc events_json enabled created_by created_at updated_at deleted_at provider scope owner_user_id
		categories_json min_priority`,
	"notification_templates": "id workspace_id category channel_id title_template body_template created_at updated_at",
	"onboarding_proposals":   "id workspace_id created_by created_at applied_at status payload_json applied_crew_id applied_result_json",
	"page_folder_acl":        "folder_id subject_type subject_id can_read can_write set_by_user_id set_at",
	"page_folders":           "id workspace_id slug name icon color owner_crew_id acl_version created_at updated_at agent_access",
	"page_grants":            "page_id subject_type subject_id level panel_ids granted_by_user_id granted_at retired_at",
	"page_panel_alerts":      "panel_id gate_key issue_id opened_at crew_id",
	"page_panel_data":        "panel_id seq payload_json produced_at producer_run_id state",
	"page_panels": `id page_id panel_id schema title owner_crew_id producer_kind producer_ref sla_seconds span config_json created_at updated_at
		producer_designated_by_user_id producer_retired_at`,
	"page_project_builds":       "id page_id source_revision source_digest state artifact_digest error requested_by created_at completed_at actor_json",
	"page_project_drafts":       "page_id source_digest revision spec_json updated_by updated_at git_commit",
	"page_project_live":         "page_id version published",
	"page_project_publications": "page_id version build_id source_revision source_digest git_commit artifact_digest spec_json checks_json actor_user_id created_at rollback_of",
	"page_project_revisions":    "page_id revision source_digest actor_user_id created_at git_commit spec_json actor_json",
	"page_project_withdrawals":  "page_id version actor_user_id created_at",
	"page_public_tokens":        "id page_id token_hash expires_at show_provenance created_by_user_id revoked_at last_seen_at created_at",
	"page_question_holds":       "message_id workspace_id chat_id page_id source",
	"page_rule_authors":         "page_id panel_id kind fingerprint set_by_user_id set_by_agent_id target_crew_id set_at",
	"page_versions":             "page_id seq spec_json author_user_id author_agent_id created_at",
	"page_webhooks":             "id panel_id token_hash name created_by_user_id created_at revoked_at last_fired_at fire_count issuer_role_counts",
	"pages": `id workspace_id slug name description owner_user_id owner_crew_id created_by_agent_id spec_json created_at updated_at folder_id pages_version icon
		color private_audience created_by_test archived_at chat_document_hidden`,
	"peer_cards": "id workspace_id agent_id user_id user_slug path bytes created_at updated_at",
	"pending_runs": `id workspace_id pipeline_id pipeline_slug inputs_json tags_json metadata_json tier_override priority debounce_key fire_at expires_at debounce_max_at
		status fired_run_id created_at updated_at invoking_user_id triggered_via triggered_by_id chain_depth chain_origin pinned_version invocation_authority
		dispatch_attempts last_error next_attempt_at chat_origin_id run_id idempotency_key due_at reason_code`,
	"pipeline_drafts":           "id workspace_id slug revision base_pipeline_id base_revision document_json updated_by created_at updated_at chat_origin_id",
	"pipeline_routine_state":    "pipeline_id schedule_id key value updated_at",
	"pipeline_run_artifacts":    "id run_id step_execution_id kind label state content_type sha256 content source error created_at crew_id",
	"pipeline_run_step_outputs": "run_id step_id output updated_at outcome_evidence_json",
	"pipeline_runs": `id workspace_id pipeline_id pipeline_slug pipeline_version status mode started_at ended_at current_step_id step_outputs_json output cost_usd
		duration_ms error_message failed_at_step error_fingerprint invoking_crew_id invoking_agent_id invoking_user_id triggered_via triggered_by_id
		idempotency_key inputs_json concurrency_key created_at updated_at definition_hash metadata_json is_replay replay_of warnings_json chain_depth
		chain_origin outcome due_at executed_definition_json invocation_authority chat_origin_id invocation_source_run_id start_phase
		outcome_evidence_required`,
	"pipeline_schedules": `id workspace_id name target_pipeline_id target_pipeline_version cron_expr timezone inputs_json enabled last_run_at last_status last_run_id next_run_at
		created_at updated_at deleted_at wake_pipeline_id wake_inputs_json wake_check_count wake_fire_count last_wake_at last_wake_status wake_fail_closed
		consecutive_failures max_consecutive_failures disabled_reason catchup_policy last_missed_count activation chat_origin_id spread_seconds
		spread_offset_seconds creator_kind creator_user_id creator_member_id creator_set_at last_skip_reason creator_setup_sha256`,
	"pipeline_step_executions": "id run_id parent_execution_id step_id execution_path attempt kind status agent_slug model started_at ended_at output error agent_wait_ms",
	"pipeline_tags":            "pipeline_id workspace_id tag",
	"pipeline_versions": `id pipeline_id version definition_json definition_hash author_type author_id parent_version change_summary created_at chat_origin_id
		authority_fingerprint publication_authority_json`,
	"pipeline_waitpoints": `token workspace_id pipeline_run_id step_id kind prompt invoking_crew_id status decision_payload decided_by_user_id timeout_at created_at decided_at
		routine_version decision_form_json answer_operation_key answer_operation_hash chat_source_id callback_token_hash`,
	"pipeline_webhooks": `id workspace_id name target_pipeline_id target_pipeline_version token signing_secret inputs_template enabled rate_limit_per_min last_fired_at
		last_status last_run_id fire_count created_at updated_at deleted_at token_hash consecutive_fire_failures ingress_profile previous_signing_secret
		previous_secret_expires_at signal_event_type signal_correlation_path`,
	"pipelines": `id workspace_id slug name description dsl_version definition_json definition_hash ephemeral workspace_visible invocation_count last_invoked_at
		last_invocation_status author_crew_id author_agent_id author_user_id author_chat_id author_run_id authored_via imported_from_url last_test_run_at
		last_test_run_passed execution_tier_json created_at updated_at deleted_at head_version status monthly_budget_usd icon color publication_revision
		chat_origin_id publication_authority_fingerprint publication_withdrawn_at publication_last_withdrawn_at`,
	"port_exposures": `id workspace_id crew_id agent_id chat_id token container_id container_ip container_port description status expires_at revoked_at revoked_reason
		created_at token_hash`,
	"project_file_blobs":         "version_id workspace_id project_id content_base64",
	"project_file_versions":      "id workspace_id project_id file_id name revision size_bytes sha256 created_at retired_at",
	"project_files":              "id workspace_id project_id name revision head_version_id retired_at created_at",
	"project_guest_issue_intake": "project_id workspace_id crew_id revision updated_by updated_at",
	"projects": `id workspace_id name slug description icon color status priority health lead_type lead_id start_date target_date created_at updated_at budget_tokens
		budget_cost`,
	"provider_login_pool_members": "pool_id credential_id priority last_selected_seq",
	"provider_login_pools":        "id workspace_id name provider mode allow_cross_owner selection_seq created_by created_at updated_at revision deleted_at",
	"recurring_issues": `id workspace_id crew_id title description priority project_id milestone_id assignee_type assignee_id labels_json cron_expression enabled next_run
		last_run run_count created_by created_at updated_at chat_origin_id`,
	"retention_settings":                "workspace_id key days updated_at updated_by",
	"routine_folder_members":            "pipeline_id folder_id workspace_id",
	"routine_folders":                   "id workspace_id name color created_by created_at updated_at icon parent_id",
	"routine_http_credential_approvals": "pipeline_id workspace_id credential_id credential_type url_template inject_as header_name query_name step_id definition_hash approved_by approved_at",
	"routine_step_effects":              "run_id operation_key workspace_id verb request_hash status_code response created_at",
	"routine_step_overrides":            "pipeline_id workspace_id step_id prompt model_override updated_at",
	"routine_templates":                 "id workspace_id name description category definition_json created_by created_at updated_at",
	"routine_test_results":              "id workspace_id definition_hash passed status tested_by tested_at",
	"routine_version_approvals":         "pipeline_id workspace_id version definition_hash author_crew_id decision approved_by approved_at",
	"run_tags":                          "run_id workspace_id tag",
	"saved_views":                       "id workspace_id user_id name filters_json sort_json view_type is_default shared created_at updated_at",
	"scheduled_jobs": `id workspace_id kind name cron_expr timezone scope target_id keep_last keep_days destination_id encryption_mode enabled notify_on_failure last_run_at
		last_status last_error last_bundle_path next_run_at created_at updated_at`,
	"service_runtime_intents": "id crew_id service_name desired_state version observed_state last_error lease_owner lease_until next_attempt_at updated_at",
	"skill_invocations":       "id skill_id agent_id workspace_id invoked_at duration_ms exit_code payload_json",
	"skills": `id name slug display_name description version author license category source config_schema tool_definitions content icon created_at updated_at
		mcp_server_command mcp_server_image mcp_transport credential_requirements dependencies tool_count defer_loading verification security_score
		security_report downloads rating_avg rating_count tags featured oci_image oci_digest sbom_url allowed_domains pricing_tier price_monthly author_id
		revenue_share_pct changelog vendor homepage spdx_license runtime maturity scan_status description_quality lifecycle_state last_used_at usage_count
		error_count locked locked_by locked_at workspace_id`,
	"slides_heads":            "workspace_id page_id schema_version head_rev order_version canonical_json content_hash",
	"slides_object_ids":       "workspace_id page_id object_id object_kind",
	"slides_receipts":         "workspace_id page_id mutation_id request_hash actor rev order_version kind content_hash",
	"slides_revisions":        "workspace_id page_id rev parent_rev order_version schema_version canonical_json content_hash actor kind mutation_id created_at",
	"subscriptions":           "id workspace_id plan_id stripe_customer_id stripe_subscription_id status current_period_start current_period_end cancel_at created_at updated_at",
	"triage_rules":            "id workspace_id name pattern match_type crew_id assignee_id priority project_id labels_json position enabled match_count created_at updated_at",
	"user_model_provenance":   "id workspace_id user_id user_slug key value quote message_id source_type recorded_at",
	"user_models":             "id workspace_id crew_id user_id user_slug path bytes created_at updated_at",
	"user_notification_prefs": "id workspace_id user_id category channel_id state created_at updated_at",
	"user_peer_consent":       "user_id workspace_id opted_out opted_out_at updated_at",
	"users":                   "id email full_name avatar_url created_at updated_at suspended_at",
	"waitpoint_trust_grants": `id workspace_id pipeline_id step_id definition_hash granted_by_user_id granted_at reason prior_approvals max_uses uses expires_at revoked_at
		revoked_by_user_id revoke_reason`,
	"workflow_states":                   "id crew_id name category color position is_default created_at",
	"workflow_templates":                "id workspace_id name description template_json icon color is_builtin created_at updated_at",
	"workspace_artifact_creation_crews": "workspace_id crew_id",
	"workspace_artifact_creation_policy": `workspace_id enabled version updated_by_user_id updated_at chat_run_create_limit run_read_limit crew_hourly_page_limit save_requires_run_token
		chat_run_create_cap`,
	"workspace_conversation_activity": "conversation_id issues routines issues_cursor routines_cursor",
	"workspace_conversation_agent_jobs": `id conversation_id message_id agent_id requested_by_user_id state assignment_id reply_message_id error created_at updated_at read_authority_json
		read_source_sha256`,
	"workspace_conversation_agents":        "conversation_id agent_id joined_by joined_at",
	"workspace_conversation_continuations": "source_conversation_id requested_by_user_id client_id request_json target_conversation_id",
	"workspace_conversation_direct_pairs":  "workspace_id user_low_id user_high_id conversation_id",
	"workspace_conversation_members":       "conversation_id user_id joined_at last_read_sequence muted is_member",
	"workspace_conversation_messages":      "id conversation_id sequence author_user_id author_agent_id client_id content created_at kind subject_agent_id mentioned_agent_ids_json source_kind",
	"workspace_conversation_outbox":        "id conversation_id message_id created_at delivered_at",
	"workspace_conversations":              "id workspace_id kind title created_by created_at updated_at last_sequence deleted_at is_direct visibility",
	"workspace_files":                      "id workspace_id rel_path size_bytes mime sha256 created_by created_at updated_at",
	"workspace_invitations":                "id workspace_id email role invited_by token expires_at accepted_at created_at access_mode rights_json",
	"workspace_mcp_servers": `id workspace_id name display_name transport endpoint command args_json env_json config_json icon enabled deleted_at created_at updated_at connector_id
		default_access`,
	"workspace_members": "id workspace_id user_id role created_at updated_at capabilities access_mode access_revision web_execution_revision",
	"workspaces": `id name slug logo_url created_at updated_at deleted_at default_container_ttl_hours preferred_language execution_tiers_json memory_config
		allow_privileged_credentials run_retention_days credential_reveal_enabled credential_audit_retention_days audit_log_retention_days page_retention_days
		approvals_retention_days pages_theme kind appearance_default guest_routine_max_run_minutes authority_revision`,
}
