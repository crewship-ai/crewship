package database

// resourceKinds are the tables that decide what crews, agents, integrations and
// routines may reach, and what the instance allows.
func resourceKinds() []accessKind {
	agent := `COALESCE((SELECT slug FROM agents WHERE id={agent_id}),'unknown agent')`
	crew := func(column string) string {
		return `COALESCE((SELECT slug FROM crews WHERE id=` + column + `),'unknown crew')`
	}
	workspace := `COALESCE((SELECT slug FROM workspaces WHERE id={workspace_id}),'unknown workspace')`
	page := `COALESCE((SELECT slug FROM pages WHERE id={page_id}),'unknown page')`
	routine := `COALESCE((SELECT slug FROM pipelines WHERE id={pipeline_id}),'unknown routine')`
	credential := `COALESCE((SELECT name FROM credentials WHERE id={credential_id}),'unknown credential')`
	conversation := `COALESCE((SELECT title FROM workspace_conversations WHERE id={conversation_id}),'unknown conversation')`

	kinds := []accessKind{
		{
			name: "workspace", table: "workspaces", key: `{id}`, who: `{slug}`, wide: true, where: `{deleted_at} IS NULL`,
			columns: []accessColumn{
				{label: "secrets can be revealed", expr: `{credential_reveal_enabled}`, show: true},
				{label: "secrets in privileged crews", expr: `COALESCE({allow_privileged_credentials},0)`, show: true},
			},
			missing: map[string]string{"credential_reveal_enabled": "0", "allow_privileged_credentials": "0"},
		},
		{
			name: "crew", table: "crews", key: `{id}`, who: `{slug}`, wide: true, where: `{deleted_at} IS NULL`,
			columns: []accessColumn{
				{label: "network", expr: `{network_mode}`, show: true},
				{label: "allowed domains", expr: `{allowed_domains}`, show: true},
				{label: "domains in use", expr: `{network_runtime_domains}`, show: true},
				{label: "private addresses", expr: `COALESCE({allow_private_endpoints},0)`, show: true},
				{label: "autonomy", expr: `{autonomy_level}`, show: true},
				{label: "behavior mode", expr: `{behavior_mode}`, show: true},
				{label: "approval of whole runs", expr: `{whole_run_approval}`, show: true},
				{label: "outer sandbox", expr: `{allow_codex_outer_sandbox}`, show: true},
				{label: "integrations", expr: `{mcp_config_json}`},
			},
			missing: map[string]string{
				"deleted_at": "NULL", "network_mode": "NULL", "allowed_domains": "NULL", "network_runtime_domains": "NULL", "allow_private_endpoints": "0",
				"autonomy_level": "NULL", "behavior_mode": "NULL", "whole_run_approval": "NULL", "allow_codex_outer_sandbox": "NULL", "mcp_config_json": "NULL",
			},
		},
		{
			// An agent hired for a while ends by itself.
			name: "agent", table: "agents", key: `{id}`, wide: true,
			who:   `{slug}||' in '||` + workspace,
			where: `{deleted_at} IS NULL AND ({ephemeral}=0 OR {expires_at} IS NULL OR ` + unexpired(`{expires_at}`) + `)`,
			columns: []accessColumn{
				// The crew and a Bedrock model decide which credentials reach it.
				{label: "crew", expr: `{crew_id}`},
				{label: "credentials for Bedrock only", expr: `CASE WHEN {llm_provider}='AWS_BEDROCK' THEN 'yes' ELSE 'no' END`, show: true},
				{label: "role", expr: `{agent_role}`, show: true},
				{label: "tools", expr: `{tool_profile}`, show: true},
				{label: "CLI tools", expr: `{cli_tools}`, show: true},
				{label: "integrations", expr: `{mcp_config_json}`},
				{label: "restricted profile", expr: `{restricted_execution_profile}`, show: true},
				{label: "schedule", expr: `CASE WHEN COALESCE({schedule_enabled},0)<>0 THEN 'on' ELSE 'off' END`, show: true, least: "off"},
			},
			missing: map[string]string{"ephemeral": "0", "expires_at": "NULL", "cli_tools": "NULL", "mcp_config_json": "NULL", "restricted_execution_profile": "NULL", "schedule_enabled": "0"},
		},
		{
			name: "skill of an agent", table: "agent_skills", key: `{agent_id}||'/'||{skill_id}`, where: `{enabled}<>0`,
			who:     `COALESCE((SELECT slug FROM skills WHERE id={skill_id}),'unknown skill')||' for '||` + agent,
			ignored: "id config created_at",
		},
		{
			name: "sign-in with another service", table: "accounts", key: `{provider}||'/'||{providerAccountId}`,
			who:     `{provider}||' for '||COALESCE((SELECT email FROM users WHERE id={userId}),'unknown account')`,
			columns: []accessColumn{{label: "account", expr: `{userId}`}},
			ignored: "id type refresh_token access_token expires_at token_type scope id_token session_state",
		},
		{
			// Without a row the key of the whole instance is used, if the server
			// has one. That is another account, so losing the row is no plain loss.
			// The same bytes are the only proof that the key is the same.
			name: "Composio key", table: "composio_settings", key: `{workspace_id}`, who: workspace,
			columns: []accessColumn{
				{label: "key", expr: `{encrypted_api_key}`},
				{label: "address", expr: `{base_url}`, show: true},
				{label: "default user", expr: `{default_user_id}`},
				{label: "default connector", expr: `{default_mcp_server_id}`},
				// rc.5 stored the key above but had no internal credential link.
				{label: "managed credential", expr: `{managed_credential_id}`, compareIfPresent: "managed_credential_id"},
			},
			narrows: "1", losing: "goes away, and a key in the server's environment would be used instead",
			owner: "workspaces", ownerKey: `{workspace_id}`,
			missing: map[string]string{"default_user_id": "NULL", "default_mcp_server_id": "NULL", "managed_credential_id": "NULL"},
			ignored: "label created_by created_at updated_at",
		},
		{
			name: "integration of an agent", table: "agent_mcp_bindings", key: `{agent_id}||'/'||{mcp_server_scope}||'/'||{mcp_server_id}`, where: `{enabled}<>0`,
			who: agent + `||' to '||{mcp_server_scope}||' integration'`,
			columns: []accessColumn{
				// An upgrade takes a deleted credential out of the row.
				{label: "credential", expr: `CASE WHEN ` + accessCredentialExists + ` THEN {credential_id} END`},
				{label: "credential approved by", expr: `CASE WHEN ` + accessCredentialExists + ` THEN {credential_approved_by} END`},
				{label: "settings", expr: `COALESCE({config_override_json},'')||char(10)||COALESCE({cred_type},'')||char(10)||COALESCE({cred_header},'')||char(10)||COALESCE({env_var_name},'')`},
			},
			narrows: `{enabled}=0`, losing: "is switched off now and would be on again",
			owner: "agents", ownerKey: `{agent_id}`,
			missing: map[string]string{"env_var_name": "NULL", "credential_approved_by": "NULL"},
			ignored: "id created_at",
		},
		{
			name: "connection of crews", table: "crew_connections", key: `{id}`, where: `{status}='active'`,
			who: crew(`{from_crew_id}`) + `||' and '||` + crew(`{to_crew_id}`),
			columns: []accessColumn{
				{label: "direction", expr: `{direction}`, show: true, least: "unidirectional"},
				{label: "files there", expr: `{forward_file_access}`, show: true, least: "none"},
				{label: "files back", expr: `{reverse_file_access}`, show: true, least: "none"},
			},
			missing: map[string]string{"forward_file_access": "'read_write'", "reverse_file_access": "'read_write'"},
			ignored: "workspace_id created_at updated_at access_version",
		},
		{
			name: "approved address", table: "crew_network_requests", key: `{id}`, where: `{state}='active'`, wide: true,
			who: `{host}||':'||{port}||' for crew '||` + crew(`{crew_id}`),
		},
		{
			// A blocking hook can also refuse work.
			name: "hook", table: "hooks_config", key: `{id}`, where: `{enabled}<>0`,
			who: `{event}||' in '||` + workspace,
			columns: []accessColumn{
				{label: "action", expr: `{handler_kind}`, show: true},
				{label: "settings", expr: `{handler_config}`},
				{label: "permission to run on the host", expr: `{host_authorization}`},
				{label: "event", expr: `{event}||char(10)||{matcher}`},
				{label: "crew", expr: `{crew_id}`},
				{label: "blocks", expr: `{blocking}`, show: true},
			},
			narrows: `{enabled}<>0 AND {blocking}<>0`,
			owner:   "workspaces", ownerKey: `{workspace_id}`,
			missing: map[string]string{"host_authorization": "''"},
			ignored: "created_by created_at updated_at",
		},
		{
			name: "notification channel", table: "notification_channels", key: `{id}`, where: `{deleted_at} IS NULL AND {enabled}<>0`,
			who: `{type}||' in '||` + workspace,
			columns: []accessColumn{
				{label: "settings", expr: `{config_json}`},
				{label: "secret", expr: `{secret_enc}`},
				{label: "service", expr: `{provider}`, show: true},
				{label: "events", expr: `{events_json}||char(10)||{categories_json}||char(10)||{min_priority}`},
				{label: "owner", expr: `{scope}||char(10)||COALESCE({owner_user_id},'')`},
			},
			missing: map[string]string{"categories_json": "'[]'", "min_priority": "'low'", "owner_user_id": "NULL", "provider": "''", "scope": "'workspace'"},
			ignored: "created_by created_at updated_at",
		},
		{
			name: "notification channel of an agent", table: "notification_channel_agents", key: `{channel_id}||'/'||{agent_id}`, who: agent,
			ignored: "id workspace_id granted_by created_at",
		},
		{
			name: "credential folder", table: "credential_folders", key: `{id}`, who: `{name}`, wide: true, existing: true,
			columns: []accessColumn{
				{label: "who can reveal", expr: `{reveal_policy}`, show: true},
				{label: "lowest security level", expr: `{min_security_level}`, show: true},
				{label: "parent folder", expr: `{parent_id}`},
			},
		},
		{
			// What the server renews by itself is compared with the credential.
			name: "field of a credential", table: "credential_fields", key: `{credential_id}||'/'||{key}`,
			who: `{key}||' of '||` + credential,
			where: accessCredentialExists + ` AND NOT ({key} IN ('refresh_token','id_token','expires_at')
				AND EXISTS(SELECT 1 FROM credentials c WHERE c.id={credential_id} AND c.type='PROVIDER_LOGIN'))`,
			columns: []accessColumn{{label: "value", expr: `COALESCE({value},{encrypted_value})`}, {label: "secret", expr: `{is_secret}`, show: true}},
			ignored: "ordinal created_at updated_at",
		},
		{
			name: "previous value of a credential", table: "credential_rotations", key: `{id}`, who: credential,
			where:   `{status}='ACTIVE' AND ` + unexpired(`{expires_at}`) + ` AND ` + accessCredentialExists,
			columns: []accessColumn{{label: "value", expr: `{old_value}`}, {label: "expiry", expr: `{expires_at}`, show: true}},
			ignored: "grace_seconds rotated_at rotated_by",
		},
		{
			name: "pool of provider logins", table: "provider_login_pools", key: `{id}`, where: `{deleted_at} IS NULL`,
			who:     `{name}||' in '||` + workspace,
			columns: []accessColumn{{label: "logins of other people", expr: `{allow_cross_owner}`, show: true, least: "0"}},
			missing: map[string]string{"deleted_at": "NULL", "revision": "1"},
			ignored: "provider mode selection_seq created_by created_at updated_at revision",
		},
		{
			name: "login in a pool", table: "provider_login_pool_members", key: `{pool_id}||'/'||{credential_id}`, who: credential, where: accessCredentialExists,
			ignored: "priority last_selected_seq",
		},
		{
			// It is good for one use within fifteen minutes.
			name: "approved use of a credential", table: "keeper_requests", key: `{id}`, who: credential, wide: true, needs: "resolved_by_user_id",
			where: `{decision}='ALLOW' AND {resolved_by_user_id} IS NOT NULL AND {approval_consumed_at} IS NULL
				AND COALESCE(julianday({decided_at})>julianday(@now,'-15 minutes'),0)`,
			missing: map[string]string{"approval_consumed_at": "NULL"},
		},
		{
			// It decides who may be refused, so a stricter setting is not a plain loss.
			name: "Keeper of a workspace", table: "keeper_governance_settings", key: `{workspace_id}`, who: workspace, wide: true,
			columns: []accessColumn{
				{label: "on", expr: `{enabled}`, show: true},
				{label: "second approver", expr: `{require_second_approver}`, show: true},
				{label: "automatic lease in seconds", expr: `{auto_lease_seconds}`, show: true},
				{label: "model credential", expr: `{gov_model_credential_id}`},
				{label: "watched behavior", expr: `{watch_spec}||char(10)||{watch_presets}`},
			},
			narrows: `{enabled}<>0 OR {require_second_approver}<>0`,
			owner:   "workspaces", ownerKey: `{workspace_id}`,
			missing: map[string]string{"require_second_approver": "0", "auto_lease_seconds": "0", "gov_model_credential_id": "NULL", "watch_spec": "''", "watch_presets": "''"},
		},
		{
			name: "Keeper of the instance", table: "keeper_runtime_settings", key: `{id}`, who: `'settings'`, wide: true,
			columns: []accessColumn{
				{label: "on", expr: `{enabled}`, show: true},
				{label: "judge", expr: `COALESCE({judge_provider},'')||char(10)||COALESCE({judge_endpoint_url},'')||char(10)||COALESCE({judge_model},'')`},
				{label: "hard gate", expr: `{judge_hard_gate}`, show: true},
			},
			narrows: `COALESCE({enabled},0)<>0`,
			missing: map[string]string{"judge_hard_gate": "NULL"},
		},
		{
			name: "routine", table: "pipelines", key: `{id}`, who: `{slug}||' in '||` + workspace, wide: true,
			where: `{deleted_at} IS NULL AND {ephemeral}=0 AND COALESCE({status},'active')<>'disabled'`,
			columns: []accessColumn{
				{label: "state", expr: `CASE WHEN {publication_withdrawn_at} IS NULL THEN COALESCE({status},'active') ELSE 'withdrawn' END`, show: true, least: "withdrawn"},
				{label: "visible to the workspace", expr: `{workspace_visible}`, show: true, least: "0"},
				{label: "crew", expr: `{author_crew_id}`},
			},
			missing: map[string]string{"publication_withdrawn_at": "NULL"},
		},
		{
			name: "approved version of a routine", table: "routine_version_approvals", key: `{pipeline_id}||'/'||{version}||'/'||{definition_hash}||'/'||{author_crew_id}`,
			who:     routine + `||' version '||{version}`,
			columns: []accessColumn{{label: "decision", expr: `{decision}`, show: true}},
			ignored: "workspace_id approved_by approved_at",
		},
		{
			name: "credential approved for an address", table: "routine_http_credential_approvals",
			key:     `{pipeline_id}||'/'||{credential_id}||'/'||{credential_type}||'/'||{url_template}||'/'||{inject_as}||'/'||{header_name}||'/'||{query_name}`,
			who:     `{credential_type}||' in '||` + routine,
			ignored: "workspace_id step_id definition_hash approved_by approved_at",
		},
		{
			// Whoever has the address can answer it.
			name: "waiting step", table: "pipeline_waitpoints", key: `{pipeline_run_id}||'/'||{step_id}||'/'||{token}`, wide: true, needs: "callback_token_hash",
			who:     `{step_id}||' in '||` + workspace,
			where:   `{status}='pending' AND {callback_token_hash} IS NOT NULL AND ({timeout_at} IS NULL OR ` + unexpired(`{timeout_at}`) + `)`,
			columns: []accessColumn{{label: "address", expr: `{callback_token_hash}`}},
		},
		{
			name: "issues from guests", table: "project_guest_issue_intake", key: `{project_id}`, who: `COALESCE((SELECT name FROM projects WHERE id={project_id}),'unknown project')`,
			columns: []accessColumn{{label: "crew", expr: `{crew_id}`}},
			ignored: "workspace_id revision updated_by updated_at",
		},
		{
			name: "comment visible to guests", table: "mission_comments", key: `{id}`, who: `{id}`, wide: true, existing: true, needs: "guest_visible",
			where:   `{guest_visible}<>0`,
			columns: []accessColumn{{label: "project", expr: `{guest_project_id}`}},
			missing: map[string]string{"guest_project_id": "NULL"},
		},
		{
			name: "published app", table: "page_project_live", key: `{page_id}`, who: page, existing: true, where: `{published}<>0`,
			missing: map[string]string{"published": "1"},
			ignored: "version",
		},
		{
			name: "page in the library", table: "artifact_library_publications", key: `{workspace_id}||'/'||{page_id}`, who: page,
			ignored: "version published_by published_at",
		},
		{
			name: "agent adding content", table: "artifact_content_consents", key: `{page_id}||'/'||{agent_id}||'/'||{id}`, where: `{ended_at} IS NULL`,
			who:     agent + `||' on '||` + page,
			columns: []accessColumn{{label: "collections", expr: `{collections_json}`}},
			ignored: "workspace_id granted_by_user_id granted_at end_reason ended_by_user_id",
		},
		{
			name: "collection of an artifact", table: "artifact_data_collections", key: `{workspace_id}||'/'||{page_id}||'/'||{name}`, wide: true, existing: true, needs: "hidden_from_clients",
			who: `{name}||' on '||` + page,
			columns: []accessColumn{
				{label: "hidden from clients", expr: `{hidden_from_clients}`, show: true, least: "1"},
				{label: "waits for approval", expr: `{waits_as_whole}`, show: true, least: "1"},
			},
			missing: map[string]string{"waits_as_whole": "0"},
		},
		{
			name: "shown entry", table: "artifact_data_documents", key: `{workspace_id}||'/'||{page_id}||'/'||{collection}||'/'||{id}`, wide: true, existing: true, needs: "awaits_show",
			who: `{collection}||' on '||` + page, where: `{awaits_show}=0`,
		},
		{
			name: "file of an agent", table: "agent_files", key: `{agent_id}||'/'||{page_id}`, who: page + `||' for '||` + agent, where: `{removed_at} IS NULL`,
			ignored: "workspace_id added_by added_at removed_by",
		},
		{
			name: "document an agent may edit", table: "craft_agent_created_documents", key: `{page_id}`, who: page, wide: true, existing: true,
			where: `{state}='ready' AND {edits_off_at} IS NULL`,
		},
		{
			name: "agent kept from editing", table: "craft_agent_consent_off", key: `{ref}`, who: page, where: "0",
			narrows: "1", losing: "goes away, and the agent could edit again",
			owner: "chats", ownerKey: `{chat_id}`,
			ignored: "workspace_id human_user_id created_at",
		},
		{
			name: "file shared with a crew", table: "crew_shared_documents", key: `{page_id}`, who: page + `||' for '||` + crew(`{crew_id}`),
			columns: []accessColumn{{label: "crew", expr: `{crew_id}`}},
			ignored: "workspace_id attachment_id source_sha256 application state created_by created_at ready_at",
		},
		{
			name: "attachment shared with a crew", table: "attachments", key: `{id}`, who: `{filename}`, wide: true, existing: true, needs: "shared_crew_id",
			where:   `{shared_crew_id} IS NOT NULL`,
			columns: []accessColumn{{label: "crew", expr: `{shared_crew_id}`}},
		},
		{
			name: "document of a chat", table: "chat_attachment_documents", key: `{page_id}`, who: page, existing: true,
			columns: []accessColumn{
				{label: "chat", expr: `{chat_id}`},
				{label: "shared", expr: `CASE WHEN {shared_at} IS NULL THEN 'no' ELSE 'yes' END`, show: true, least: "no"},
			},
			ignored: "workspace_id attachment_id source_sha256 application state created_by created_at ready_at",
		},
		{
			name: "agent in a conversation", table: "workspace_conversation_agents", key: `{conversation_id}||'/'||{agent_id}`, who: agent + `||' in '||` + conversation,
			ignored: "joined_by joined_at",
		},
		{
			name: "agents making artifacts", table: "workspace_artifact_creation_policy", key: `{workspace_id}`, who: workspace, where: `{enabled}<>0`,
			columns: []accessColumn{
				{label: "saving needs the token of a run", expr: `{save_requires_run_token}`, show: true},
			},
			narrows: `{save_requires_run_token}<>0`,
			owner:   "workspaces", ownerKey: `{workspace_id}`,
			// How many, not whether; an upgrade sets the cap.
			ignored: "version updated_by_user_id updated_at chat_run_create_limit chat_run_create_cap run_read_limit crew_hourly_page_limit",
		},
		{
			name: "crew making artifacts", table: "workspace_artifact_creation_crews", key: `{workspace_id}||'/'||{crew_id}`, who: crew(`{crew_id}`),
		},
		{
			name: "person who refused to be remembered", table: "user_peer_consent", key: `{workspace_id}||'/'||{user_id}`, where: "0",
			who:     `COALESCE((SELECT email FROM users WHERE id={user_id}),'unknown account')`,
			narrows: `{opted_out}<>0`, losing: "would be remembered again",
			owner: "users", ownerKey: `{user_id}`,
			ignored: "opted_out_at updated_at",
		},
		{
			name: "backup key", table: "backup_recipients", key: `{id}`, who: `{name}`,
			columns: []accessColumn{{label: "key", expr: `{public_key}`}},
			ignored: "holder created_by created_at",
		},
		{
			name: "offsite backup destination", table: "backup_offsite_destinations", key: `{id}`, who: `{name}`, wide: true,
			columns: []accessColumn{
				{label: "address", expr: `{endpoint}||'/'||{bucket}||'/'||{prefix}`, show: true},
				{label: "key", expr: `{access_key_id}||char(10)||{secret_enc}`},
				{label: "private addresses", expr: `{allow_private_network}`, show: true, least: "0"},
			},
		},
		{
			name: "backup destination", table: "backup_destinations", key: `{id}`, who: `{name}`, wide: true, where: `{enabled}<>0`,
			columns: []accessColumn{
				{label: "address", expr: `COALESCE({endpoint},'')||'/'||COALESCE({bucket},'')||'/'||COALESCE({prefix},'')||'/'||COALESCE({local_path},'')`, show: true},
				{label: "key", expr: `COALESCE({access_key_ref},'')||char(10)||COALESCE({secret_key_ref},'')`},
			},
		},
		{
			// The other settings are limits, defaults and records of the server.
			name: "instance setting", table: "app_settings", key: `{key}`, who: `{key}`,
			where: `{key} LIKE 'smtp.password%' OR ({key} LIKE 'oauth.%' AND {key} LIKE '%.client_secret') OR ({key} LIKE 'webhook.%' AND {key} LIKE '%.secret')
				OR {key} LIKE 'notify.provider.%' OR {key}='container.crew_networks'`,
			columns: []accessColumn{{label: "value", expr: `{value}`}},
			// Without the row the service is allowed and the crews share a network.
			narrows: `{key} LIKE 'notify.provider.%' OR {key}='container.crew_networks'`,
			ignored: "updated_at",
		},
		{
			name: "author of a page rule", table: "page_rule_authors", key: `{page_id}||'/'||{panel_id}||'/'||{kind}||'/'||{fingerprint}`, who: page, existing: true,
			columns: []accessColumn{
				{label: "author", expr: `COALESCE({set_by_user_id},'')||'/'||COALESCE({set_by_agent_id},'')`},
				{label: "crew", expr: `{target_crew_id}`},
			},
			ignored: "set_at",
		},
		{
			name: "source of a page panel", table: "page_panels", key: `{id}`, who: `{panel_id}||' on '||` + page, wide: true, existing: true,
			columns: []accessColumn{
				{label: "source", expr: `{producer_kind}||char(10)||{producer_ref}`},
				{label: "crew", expr: `{owner_crew_id}`},
				{label: "chosen by", expr: `{producer_designated_by_user_id}`},
				{label: "state", expr: `CASE WHEN {producer_retired_at} IS NULL THEN 'active' ELSE 'retired' END`, show: true, least: "retired"},
			},
			missing: map[string]string{"producer_designated_by_user_id": "NULL", "producer_retired_at": "NULL"},
		},
	}
	for _, scope := range []struct{ name, table, place, owner, holder string }{
		{"workspace", "workspace_mcp_servers", workspace, "workspaces", `{workspace_id}`},
		{"crew", "crew_mcp_servers", crew(`{crew_id}`), "crews", `{crew_id}`},
	} {
		ignored := "id display_name icon connector_id created_at updated_at"
		if scope.name == "crew" {
			ignored += " workspace_mcp_server_id"
		}
		kinds = append(kinds, accessKind{
			name: "integration of a " + scope.name, table: scope.table, key: scope.holder + `||'/'||{name}||'/'||{id}`, who: `{name}||' in '||` + scope.place,
			where: `{deleted_at} IS NULL AND {enabled}<>0`,
			columns: []accessColumn{
				{label: "address or command", expr: `{transport}||char(10)||COALESCE({endpoint},'')||char(10)||COALESCE({command},'')||char(10)||COALESCE({args_json},'')`},
				{label: "settings", expr: `COALESCE({env_json},'')||char(10)||COALESCE({config_json},'')`},
				{label: "agents", expr: `{default_access}`, show: true, least: "bound-only"},
			},
			missing: map[string]string{"default_access": "'all'", "connector_id": "NULL"},
			ignored: ignored,
		}, accessKind{
			// A tool without a row is allowed.
			name: "tool of a " + scope.name + " integration", table: "mcp_tool_bindings", key: `{mcp_server_scope}||'/'||{mcp_server_id}||'/'||{tool_name}`,
			who:     `{tool_name}||' of '||COALESCE((SELECT name FROM ` + scope.table + ` WHERE id={mcp_server_id}),'unknown integration')`,
			where:   `{enabled}<>0 AND {mcp_server_scope}='` + scope.name + `'`,
			narrows: `{enabled}=0 AND {mcp_server_scope}='` + scope.name + `'`, losing: "is switched off now and would be on again",
			owner: scope.table, ownerKey: `{mcp_server_id}`,
			ignored: "id description created_at updated_at",
		})
	}
	for _, automation := range []struct{ name, table, does string }{
		{"schedule of a routine", "pipeline_schedules", `{target_pipeline_id}||char(10)||COALESCE({creator_user_id},'')`},
		{"automation", "automations", `{event_type}||char(10)||{matcher_json}||char(10)||{action_kind}||char(10)||{action_config_json}`},
		{"scheduled job", "scheduled_jobs", `{kind}||char(10)||{scope}||char(10)||COALESCE({target_id},'')||char(10)||COALESCE({destination_id},'')||char(10)||{encryption_mode}`},
		{"recurring issue", "recurring_issues", `COALESCE({crew_id},'')||char(10)||COALESCE({assignee_type},'')||char(10)||COALESCE({assignee_id},'')`},
		{"triage rule", "triage_rules", `COALESCE({crew_id},'')||char(10)||COALESCE({assignee_id},'')||char(10)||{pattern}||char(10)||{match_type}`},
	} {
		where := `{enabled}<>0`
		if automation.table == "pipeline_schedules" || automation.table == "automations" {
			where += ` AND {deleted_at} IS NULL`
		}
		var missing map[string]string
		if automation.table == "pipeline_schedules" {
			missing = map[string]string{"creator_user_id": "NULL"}
		}
		kinds = append(kinds, accessKind{
			name: automation.name, table: automation.table, key: `{id}`, who: `COALESCE({` + automationTitle(automation.table) + `},'unnamed')`, wide: true, where: where,
			columns: []accessColumn{{label: "what it does", expr: automation.does}},
			missing: missing,
		})
	}
	return kinds
}

func automationTitle(table string) string {
	if table == "recurring_issues" {
		return "title"
	}
	return "name"
}
