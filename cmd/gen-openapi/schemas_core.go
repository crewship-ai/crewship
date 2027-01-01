package main

// coreResourceSchemas returns the OpenAPI components for the core resource
// surface.  Keep this map separate from route discovery: these shapes are
// contracts of the handlers, not properties inferred from database columns.
// In particular, request schemas intentionally do not reuse response schemas
// because the create and patch handlers accept different fields.
func coreResourceSchemas() map[string]any {
	stringSchema := func() map[string]any { return map[string]any{"type": "string"} }
	intSchema := func() map[string]any { return map[string]any{"type": "integer", "format": "int32"} }
	numberSchema := func() map[string]any { return map[string]any{"type": "number", "format": "double"} }
	boolSchema := func() map[string]any { return map[string]any{"type": "boolean"} }
	nullableString := func() map[string]any {
		return map[string]any{"type": "string", "nullable": true}
	}
	nullableInt := func() map[string]any {
		return map[string]any{"type": "integer", "format": "int32", "nullable": true}
	}
	nullableBool := func() map[string]any {
		return map[string]any{"type": "boolean", "nullable": true}
	}
	arrayOf := func(items map[string]any) map[string]any {
		return map[string]any{"type": "array", "items": items}
	}
	ref := func(name string) map[string]any {
		return map[string]any{"$ref": "#/components/schemas/" + name}
	}
	object := func(properties map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	requestObject := func(properties map[string]any, required ...string) map[string]any {
		return object(properties, required...)
	}

	workspaceCounts := object(map[string]any{
		"crews": intSchema(), "agents": intSchema(), "members": intSchema(),
	}, "crews", "agents", "members")
	crewCounts := object(map[string]any{
		"agents": intSchema(), "members": intSchema(),
	}, "agents", "members")
	agentCounts := object(map[string]any{
		"skills": intSchema(), "credentials": intSchema(), "chats": intSchema(),
	}, "skills", "credentials", "chats")
	agentCrew := nullableObject(object(map[string]any{
		"name": stringSchema(), "slug": stringSchema(),
		"color": nullableString(), "avatar_style": nullableString(),
	}, "name", "slug", "color", "avatar_style"))

	workspace := object(map[string]any{
		"id": stringSchema(), "name": stringSchema(), "slug": stringSchema(),
		// "personal": made at sign-up for its owner alone (their personal account).
		"kind": map[string]any{"type": "string", "enum": []string{"team", "personal"}},
		// Whose personal account it is; absent on a team workspace.
		"personal_owner_id": stringSchema(),
		"logo_url":          nullableString(), "preferred_language": nullableString(), "pages_theme": pagesThemeSchema(), "appearance_default": appearanceDefaultSchema(),
		"created_at": stringSchema(), "updated_at": stringSchema(),
		"currentUserRole":              nullableString(),
		"currentUserCapabilities":      arrayOf(stringSchema()),
		"allow_privileged_credentials": boolSchema(),
		"run_retention_days":           nullableInt(),
		// #1887 — audit retention windows. Nullable because null ("use the
		// product default") and 0 ("keep forever") are different answers.
		"credential_audit_retention_days": nullableInt(),
		"audit_log_retention_days":        nullableInt(),
		// #2233 — the approvals_queue sweep window, same null/0 semantics
		// as the audit pair.
		"approvals_retention_days": nullableInt(),
		// Hard limit for one Guest-published routine run.
		"guest_routine_max_run_minutes": map[string]any{"type": "integer", "minimum": 1, "maximum": 240},
		"_count":                        ref("WorkspaceCounts"),
		"_count_crews":                  intSchema(), "_count_agents": intSchema(), "_count_members": intSchema(),
	}, "id", "name", "slug", "kind", "created_at", "updated_at", "allow_privileged_credentials",
		"logo_url", "preferred_language", "pages_theme", "appearance_default", "run_retention_days", "credential_audit_retention_days", "audit_log_retention_days",
		"approvals_retention_days", "guest_routine_max_run_minutes")

	crewTool := object(map[string]any{"name": stringSchema(), "version": stringSchema()}, "name", "version")
	crewEnvironment := object(map[string]any{
		"configuration_visible": boolSchema(), "configured": boolSchema(), "privileged": boolSchema(),
		"features": arrayOf(stringSchema()), "tools": arrayOf(crewTool),
	}, "configuration_visible", "configured", "privileged", "features", "tools")
	crew := object(map[string]any{
		"id": stringSchema(), "workspace_id": stringSchema(), "name": stringSchema(), "slug": stringSchema(),
		"description": nullableString(), "color": nullableString(), "icon": nullableString(), "avatar_style": nullableString(),
		"container_memory_mb": intSchema(), "container_cpus": numberSchema(), "container_ttl_hours": nullableInt(),
		"network_mode": stringSchema(), "network_mode_enforced": boolSchema(), "network_mode_unenforced_reason": stringSchema(),
		"network_apply_state": stringSchema(), "network_apply_error": stringSchema(), "allowed_domains": arrayOf(stringSchema()), "allow_private_endpoints": boolSchema(),
		"mcp_config_json": nullableString(), "escalation_config": nullableString(), "runtime_image": nullableString(),
		"devcontainer_config": nullableString(), "mise_config": nullableString(), "services_json": nullableString(),
		"environment":  ref("CrewEnvironmentSummary"),
		"cached_image": nullableString(), "config_hash": nullableString(), "issue_prefix": nullableString(),
		"max_ephemeral_agents": intSchema(), "created_at": stringSchema(), "updated_at": stringSchema(),
		"_count": ref("CrewCounts"),
	}, "id", "workspace_id", "name", "slug", "container_memory_mb", "container_cpus", "network_mode",
		"network_mode_enforced", "allowed_domains", "allow_private_endpoints", "max_ephemeral_agents", "created_at", "updated_at", "_count",
		"description", "color", "icon", "avatar_style", "container_ttl_hours", "issue_prefix")

	agent := object(map[string]any{
		"human_inbox_enabled":  boolSchema(),
		"credential_readiness": ref("RemainingAgentCredentialReadinessV1"),
		"id":                   stringSchema(), "crew_id": nullableString(), "workspace_id": stringSchema(), "name": stringSchema(), "slug": stringSchema(),
		"description": nullableString(), "role_title": nullableString(), "agent_role": stringSchema(), "lead_mode": nullableString(), "status": stringSchema(),
		"cli_adapter": stringSchema(), "llm_provider": nullableString(), "llm_model": nullableString(), "system_prompt": nullableString(),
		"avatar_seed": nullableString(), "avatar_style": nullableString(), "avatar_url": nullableString(), "timeout_seconds": intSchema(),
		"restricted_execution_profile": map[string]any{"type": "string", "enum": []string{"disabled", "responses_text", "native_api_key"}},
		"tool_profile":                 stringSchema(), "memory_enabled": boolSchema(), "cli_tools": nullableString(), "schedule_cron": nullableString(),
		"schedule_prompt": nullableString(), "schedule_enabled": boolSchema(), "schedule_last_run": nullableString(), "schedule_next_run": nullableString(),
		"schedule_artifact_access":  map[string]any{"type": "string", "enum": []string{"active", "stopped"}},
		"schedule_stopped_reason":   map[string]any{"type": "string"},
		"webhook_artifact_access":   map[string]any{"type": "string"},
		"webhook_stopped_reason":    map[string]any{"type": "string"},
		"webhook_require_timestamp": boolSchema(), "webhook_secret_set": nullableBool(), "mcp_config_json": nullableString(),
		"created_at": stringSchema(), "updated_at": stringSchema(), "crew": ref("AgentCrew"), "_count": ref("AgentCounts"),
		"current_user_can_share_files": boolSchema(),
		"created_by_user_id":           stringSchema(), "ephemeral": boolSchema(), "expires_at": nullableString(), "expired_at": nullableString(),
		"parent_lead_id": nullableString(), "hire_reason": nullableString(),
		// ask_forms / suggested_prompts are *string WITHOUT omitempty on
		// agentResponse, so every row carries them (null when unset) —
		// the schema must admit both (#2623).
		"ask_forms": nullableString(), "suggested_prompts": nullableString(),
		// pays_with (docs/prd/provider-logins.md §10.3): the provider login
		// this agent's model is paid with, null when none. GET only.
		"pays_with": map[string]any{"type": "object", "nullable": true, "properties": map[string]any{
			"credential_id": stringSchema(), "name": stringSchema(), "login": ref("ProviderLogin"),
		}, "required": []string{"credential_id", "name", "login"}},
	}, "id", "workspace_id", "name", "slug", "agent_role", "status", "cli_adapter", "timeout_seconds", "tool_profile", "pays_with", "restricted_execution_profile",
		"memory_enabled", "schedule_enabled", "webhook_require_timestamp", "created_at", "updated_at", "crew", "_count", "ephemeral",
		"crew_id", "description", "role_title", "lead_mode", "llm_provider", "llm_model", "system_prompt",
		"avatar_seed", "avatar_style", "avatar_url", "cli_tools", "schedule_cron", "schedule_prompt",
		"schedule_last_run", "schedule_next_run", "expires_at", "expired_at", "parent_lead_id", "hire_reason",
		"ask_forms", "suggested_prompts")

	project := object(map[string]any{
		"id": stringSchema(), "workspace_id": stringSchema(), "name": stringSchema(), "slug": stringSchema(),
		"description": nullableString(), "icon": nullableString(), "color": stringSchema(), "status": stringSchema(),
		"priority": stringSchema(), "health": stringSchema(), "lead_type": nullableString(), "lead_id": nullableString(),
		"lead_name": nullableString(), "start_date": nullableString(), "target_date": nullableString(),
		"created_at": stringSchema(), "updated_at": stringSchema(), "issue_count": intSchema(), "done_count": intSchema(), "progress": intSchema(),
	}, "id", "workspace_id", "name", "slug", "color", "status", "priority", "health", "created_at", "updated_at", "issue_count", "done_count", "progress",
		"description", "icon", "lead_type", "lead_id", "start_date", "target_date")

	return map[string]any{
		"Workspace": workspace, "WorkspaceList": arrayOf(ref("Workspace")), "WorkspaceCounts": workspaceCounts,
		"CrewEnvironmentSummary": crewEnvironment,
		"Crew":                   crew, "CrewList": arrayOf(ref("Crew")), "CrewCounts": crewCounts,
		"Agent": agent, "AgentList": arrayOf(ref("Agent")), "AgentCrew": agentCrew, "AgentCounts": agentCounts,
		"Project": project, "ProjectList": arrayOf(ref("Project")),
		// ProjectListItem is retained as an alias for the name used by the
		// existing route catalog. List and detail handlers return the same
		// projectResponse shape.
		"ProjectListItem": project,

		// The create/update request bodies for workspaces, crews, agents and
		// projects live in schemas_request_core_resources_v2.go (Core…RequestV2);
		// the copies that used to sit here were never referenced by any
		// operation (#1849).
		"HireRequest": requestObject(map[string]any{
			"crew_id": stringSchema(), "crew_slug": stringSchema(), "template_slug": stringSchema(), "model": stringSchema(), "ttl_minutes": intSchema(), "reason": stringSchema(), "parent_lead_id": stringSchema(),
		}),
		"HireResponse": object(map[string]any{
			"id": stringSchema(), "crew_id": nullableString(), "workspace_id": stringSchema(), "slug": stringSchema(), "name": stringSchema(), "status": stringSchema(), "ephemeral": boolSchema(), "expires_at": nullableString(), "expired_at": nullableString(), "parent_lead_id": nullableString(), "hire_reason": nullableString(), "pending_review": boolSchema(), "inbox_item_id": stringSchema(), "approval_id": stringSchema(), "decision": stringSchema(),
		}, "id", "crew_id", "workspace_id", "slug", "name", "status", "ephemeral", "expires_at", "expired_at", "parent_lead_id", "hire_reason", "pending_review", "decision"),
	}
}
