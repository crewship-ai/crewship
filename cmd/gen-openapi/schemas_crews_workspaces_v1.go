package main

// crewWorkspaceGETSchemaCatalogV1 is the isolated, audited catalog for the
// crew/workspace read sub-resources. These handlers return a mix of DTOs,
// arrays, and envelopes, so they are kept out of the shared schema modules.
func crewWorkspaceGETSchemaCatalogV1() (map[string]map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	number := func() map[string]any { return map[string]any{"type": "number"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	anyObject := func() map[string]any { return map[string]any{"type": "object", "additionalProperties": true} }
	object := func(fields ...map[string]any) map[string]any {
		properties := map[string]any{}
		for _, fieldSet := range fields {
			for name, schema := range fieldSet {
				properties[name] = schema
			}
		}
		return map[string]any{"type": "object", "properties": properties}
	}
	array := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	response := func(name string) DomainSchema { return DomainSchema{Response: ref(name)} }

	schemas := map[string]any{}
	routes := map[string]map[string]DomainSchema{"crew-workspace-get": {}}
	add := func(path, name string, schema map[string]any) {
		schemas[name] = schema
		routes["crew-workspace-get"]["GET "+path] = response(name)
	}
	addList := func(path, name string, item map[string]any) { add(path, name, array(item)) }

	// Explicit Guest crew projections never inherit the full configuration DTO.
	sharedAgent := object(map[string]any{"id": str(), "name": str(), "slug": str(), "agent_role": str(), "status": str()})
	sharedAgent["required"] = []string{"id", "name", "slug", "agent_role", "status"}
	sharedAgent["additionalProperties"] = false
	schemas["SharedCrewAgent"] = sharedAgent
	shared := object(map[string]any{"id": str(), "name": str(), "slug": str(), "restricted": map[string]any{"type": "boolean", "enum": []bool{true}}, "agent_count": map[string]any{"type": "integer", "minimum": 0}, "agents": array(ref("SharedCrewAgent"))})
	shared["required"] = []string{"id", "name", "slug", "restricted", "agent_count"}
	shared["additionalProperties"] = false
	schemas["SharedCrew"] = shared
	add("/api/v1/crews/{crewId}", "CrewRead", map[string]any{"oneOf": []any{ref("Crew"), ref("SharedCrew")}})
	schemas["CrewList"] = array(ref("CrewRead"))
	readiness := object(map[string]any{
		"state":            map[string]any{"type": "string", "enum": []string{"unknown", "blocked"}},
		"reasons":          array(str()),
		"requires_consent": boolean(),
	})
	readiness["description"] = "Returned for codex_readiness=1 on full crew detail or codex_readiness=new before crew creation. Unknown does not verify shell execution."
	readiness["required"] = []string{"state"}
	schemas["CodexReadiness"] = readiness
	report := object(map[string]any{"codex_readiness": ref("CodexReadiness")})
	report["required"] = []string{"codex_readiness"}
	report["additionalProperties"] = false
	add("/api/v1/crews", "CrewListResponse", map[string]any{
		"description": "The default response is a crew array. With codex_readiness=new, unrestricted callers receive a readiness report. Restricted callers still receive the shared crew array.",
		"oneOf":       []any{ref("CrewList"), report},
	})
	decision := object(map[string]any{"state": map[string]any{"type": "string", "enum": []string{"allowed", "conditional", "denied"}}, "reason": str()})
	decision["required"] = []string{"state", "reason"}
	decision["additionalProperties"] = false
	schemas["CrewAccessDecision"] = decision
	actions := object(map[string]any{"view": ref("CrewAccessDecision"), "use": ref("CrewAccessDecision"), "manage": ref("CrewAccessDecision")})
	actions["required"] = []string{"view", "use", "manage"}
	actions["additionalProperties"] = false
	own := object(map[string]any{"crew_id": str(), "actions": actions})
	own["required"] = []string{"crew_id", "actions"}
	own["additionalProperties"] = false
	add("/api/v1/crews/{crewId}/access/me", "CrewAccessMe", own)

	member := object(map[string]any{"user_id": str(), "user_name": str(), "email": str(), "role": str(), "capabilities": array(str()), "created_at": str()})
	pipeline := object(map[string]any{
		"step_count":   integer(),
		"id":           str(),
		"workspace_id": str(),
		"name":         str(),
		"slug":         str(),
		"description":  str(),
		"version":      integer(),
		"enabled":      boolean(),
		"created_at":   str(),
		"updated_at":   str(),
		// draft (#2560): the pending pipeline_drafts row for the slug —
		// present on list and detail only while one exists.
		"draft": object(map[string]any{"id": str(), "revision": integer(), "updated_at": str(), "updated_by": str()}),
		// files (#2560, detail only): what the routine runs, with presence
		// and size read from the author crew's share when reachable.
		"files": array(object(map[string]any{
			"path": str(), "language": str(), "interpreter": str(), "step_ids": array(str()),
			"description": str(), "size_bytes": integer(), "updated_at": str(), "present": boolean(),
			"status": map[string]any{"type": "string", "enum": []string{"present", "missing", "unverified"}},
		})),
	})

	add("/api/v1/crews/{crewId}/capabilities", "CrewCapabilitiesResponseV1", object(map[string]any{"crew_id": str(), "crew_slug": str(), "container": anyObject(), "integrations": array(anyObject()), "agents": array(object(map[string]any{"slug": str(), "name": str()})), "runtimes": anyObject(), "schema": anyObject()}))
	add("/api/v1/crews/{crewId}/services", "CrewServicesResponseV1", object(map[string]any{"services": array(object(map[string]any{"name": str(), "image": str(), "type": str(), "status": str(), "ports": array(str())}))}))
	add("/api/v1/crews/{crewId}/containers", "CrewContainersResponseV1", object(map[string]any{"containers": array(object(map[string]any{"name": str(), "image": str(), "kind": str(), "status": str(), "cpu_percent": number(), "memory_mb": integer(), "agent_count": integer()}))}))
	add("/api/v1/crews/{crewId}/credential-readiness", "CrewCredentialReadinessResponseV1", object(map[string]any{"crew_id": str(), "ready": boolean(), "credentials": array(object(map[string]any{"id": str(), "name": str(), "type": str(), "reason": str()}))}))
	add("/api/v1/crews/{crewId}/container-status", "CrewContainerStatusResponseV1", object(map[string]any{"status": str(), "container_id": str(), "crew_id": str(), "running": boolean(), "message": str()}))
	addList("/api/v1/crews/{crewId}/members", "CrewMembersResponseV1", member)
	addList("/api/v1/crews/{crewId}/integrations", "CrewIntegrationsResponseV1", object(map[string]any{"id": str(), "name": str(), "display_name": str(), "enabled": boolean(), "status": str()}))
	addList("/api/v1/crews/{crewId}/integrations/{integrationId}/tools", "CrewIntegrationToolsResponseV1", object(map[string]any{"name": str(), "description": str(), "enabled": boolean(), "input_schema": anyObject()}))
	// assignmentListItem (internal/api/assignments.go). The previous
	// declaration named issue_id/agent_id/updated_at, which the handler has
	// never emitted, and lacked everything it does; graded by
	// openapi_schema_keys_test.go now. queued_reason is omitempty, so it is
	// the one field left out of required.
	assignment := object(map[string]any{
		"id": str(), "task": str(), "status": str(),
		"assigned_by_name": str(), "assigned_by_slug": str(), "assigned_to_name": str(), "assigned_to_slug": str(),
		"result_summary": nullable("string"), "error_message": nullable("string"), "queued_reason": nullable("string"),
		"started_at": nullable("string"), "finished_at": nullable("string"), "created_at": str(),
	})
	assignment["required"] = []string{"id", "task", "status", "assigned_by_name", "assigned_by_slug", "assigned_to_name", "assigned_to_slug",
		"result_summary", "error_message", "started_at", "finished_at", "created_at"}
	addList("/api/v1/crews/{crewId}/assignments", "CrewAssignmentsResponseV1", assignment)
	// #5603: assignee and status filters run before LIMIT/OFFSET and the
	// filtered total goes out in X-Total-Count (writeListMeta). The inferred
	// query params carry no description; these overrides replace them by
	// name and add the paging params the helper hides from inference.
	assignmentsList := routes["crew-workspace-get"]["GET /api/v1/crews/{crewId}/assignments"]
	assignmentsList.Parameters = []map[string]any{
		{"name": "assigned_to", "in": "query", "required": false, "schema": str(), "description": "Assignee agent id or slug, resolved only within the request's workspace. An unknown agent yields an empty array."},
		{"name": "status", "in": "query", "required": false, "schema": str(), "description": "Comma-separated statuses (case-insensitive): PENDING, QUEUED, RUNNING, COMPLETED, FAILED, CANCELLED. Any other value is 400."},
		{"name": "limit", "in": "query", "required": false, "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 50}},
		{"name": "offset", "in": "query", "required": false, "schema": map[string]any{"type": "integer", "minimum": 0, "default": 0}},
	}
	assignmentsList.SuccessHeaders = map[string]any{
		"X-Total-Count": map[string]any{"description": "Assignments matching the filters, before pagination", "schema": map[string]any{"type": "integer", "minimum": 0}},
		"X-Limit":       map[string]any{"description": "Page size applied", "schema": integer()},
		"X-Offset":      map[string]any{"description": "Offset applied", "schema": integer()},
	}
	routes["crew-workspace-get"]["GET /api/v1/crews/{crewId}/assignments"] = assignmentsList
	addList("/api/v1/crews/{crewId}/missions", "CrewMissionsResponseV1", object(map[string]any{"id": str(), "title": str(), "description": str(), "status": str(), "created_at": str(), "updated_at": str()}))
	// The crew issue sub-resources (GET .../issues/{identifier}, /activity,
	// /runs, /comments, /relations, /subtasks), /escalations and /provision
	// are described by schemas_final_workflow_issues.go and
	// schemas_remaining_crew_agent.go, which win the merge; the V1 entries
	// that used to sit here were unreachable (#1849).
	add("/api/v1/crews/{crewId}/missions/{missionId}", "CrewMissionResponseV1", object(map[string]any{"id": str(), "title": str(), "description": str(), "status": str(), "tasks": array(anyObject()), "created_at": str(), "updated_at": str()}))
	add("/api/v1/crews/{crewId}/persona", "CrewPersonaResponseV1", object(map[string]any{"crew_id": str(), "content": str(), "version": integer(), "created_at": str(), "updated_at": str()}))
	crewPolicy := object(map[string]any{"crew_id": str(), "autonomy_level": str(), "behavior_mode": str(), "whole_run_approval": boolean(), "set_by_user_id": str(), "set_at": str(), "reason": str()})
	crewPolicy["required"] = []string{"crew_id", "autonomy_level", "behavior_mode", "whole_run_approval"}
	add("/api/v1/crews/{crewId}/policy", "CrewPolicyResponseV1", crewPolicy)
	add("/api/v1/crews/{crewId}/peer-conversations", "CrewPeerConversationsResponseV1", array(anyObject()))
	add("/api/v1/crews/{crewId}/standup", "CrewStandupResponseV1", object(map[string]any{"crew_id": str(), "date": str(), "summary": str(), "items": array(anyObject())}))
	add("/api/v1/crews/{crewId}/port-expose", "CrewPortExposeResponseV1", array(object(map[string]any{"id": str(), "port": integer(), "host": str(), "status": str(), "created_at": str()})))
	add("/api/v1/crews/{crewId}/git-diff", "CrewGitDiffResponseV1", object(map[string]any{"diff": str(), "base_ref": str(), "head_ref": str(), "files": array(anyObject())}))

	addList("/api/v1/workspaces/{workspaceId}/members", "WorkspaceMembersResponseV1", member)
	addList("/api/v1/workspaces/{workspaceId}/invitations", "WorkspaceInvitationsResponseV1", object(map[string]any{"id": str(), "email": str(), "role": str(), "status": str(), "expires_at": str(), "created_at": str()}))
	add("/api/v1/workspaces/{workspaceId}/members/capabilities", "WorkspaceCapabilitiesResponseV1", object(map[string]any{"members": array(object(map[string]any{"user_id": str(), "role": str(), "capabilities": array(str())}))}))
	add("/api/v1/workspaces/{workspaceId}/members/{memberId}/capabilities", "WorkspaceMemberCapabilitiesResponseV1", object(map[string]any{"user_id": str(), "role": str(), "capabilities": array(str())}))
	addList("/api/v1/workspaces/{workspaceId}/pipelines", "WorkspacePipelinesResponseV1", pipeline)
	add("/api/v1/workspaces/{workspaceId}/pipelines/{slug}", "WorkspacePipelineResponseV1", pipeline)
	addList("/api/v1/workspaces/{workspaceId}/pipelines/{slug}/overrides", "WorkspacePipelineOverridesResponseV1", object(map[string]any{"step_id": str(), "agent_slug": str(), "enabled": boolean(), "config": anyObject()}))
	addList("/api/v1/workspaces/{workspaceId}/pipelines/{slug}/versions", "WorkspacePipelineVersionsResponseV1", object(map[string]any{"version": integer(), "definition": anyObject(), "created_at": str(), "created_by": str()}))
	add("/api/v1/workspaces/{workspaceId}/pipelines/{slug}/versions/{n}", "WorkspacePipelineVersionResponseV1", object(map[string]any{"version": integer(), "definition": anyObject(), "created_at": str(), "created_by": str()}))
	add("/api/v1/workspaces/{workspaceId}/pipelines/{slug}/diff", "WorkspacePipelineDiffResponseV1", object(map[string]any{"from_version": integer(), "to_version": integer(), "diff": str()}))
	add("/api/v1/workspaces/{workspaceId}/pipelines/{slug}/export", "WorkspacePipelineExportResponseV1", object(map[string]any{"name": str(), "slug": str(), "definition": anyObject(), "version": integer()}))
	add("/api/v1/workspaces/{workspaceId}/pipelines/{slug}/budget", "WorkspacePipelineBudgetResponseV1", object(map[string]any{"slug": str(), "has_budget": boolean(), "monthly_budget_usd": number(), "month": str(), "spent_usd": number(), "pct_used": number(), "over_budget": boolean()}))
	add("/api/v1/workspaces/{workspaceId}/pipelines/budget-summary", "WorkspacePipelineBudgetSummaryResponseV1", object(map[string]any{"month": str(), "total_budget_usd": number(), "total_spent_usd": number(), "pipelines": array(anyObject())}))
	pending := object(map[string]any{
		"id": str(), "pipeline_slug": str(), "pinned_version": nullable("integer"), "debounce_key": str(),
		"priority": integer(), "fire_at": str(), "expires_at": nullable("string"), "next_attempt_at": nullable("string"),
		"status":      map[string]any{"type": "string", "enum": []string{"pending", "fired", "failed", "expired", "cancelled"}},
		"reason_code": str(), "run_id": str(), "dispatch_attempts": integer(), "last_error": str(), "can_cancel": boolean(),
		"inputs": map[string]any{"type": "object", "additionalProperties": true, "description": "Read-only preset projection: safe primitives, type markers for credential/file/redacted values, empty containers for structured values. Not replay inputs."},
	})
	pending["required"] = []string{"inputs", "pinned_version", "id", "pipeline_slug", "priority", "fire_at", "expires_at", "next_attempt_at", "status", "run_id", "dispatch_attempts", "last_error", "can_cancel", "reason_code"}
	addList("/api/v1/workspaces/{workspaceId}/pipelines/pending", "WorkspacePendingRunsResponseV1", pending)
	add("/api/v1/workspaces/{workspaceId}/pipeline-pending/{pendingId}", "WorkspacePendingRunResponseV1", pending)
	addList("/api/v1/workspaces/{workspaceId}/pipeline-webhooks", "WorkspacePipelineWebhooksResponseV1", object(map[string]any{
		"ingress_profile": map[string]any{"type": "string", "enum": []string{"crewship", "github"}},
		"id":              str(), "workspace_id": str(), "name": str(), "target_pipeline_slug": str(), "token": str(), "signing_secret_set": boolean(), "inputs_template": anyObject(), "enabled": boolean(), "rate_limit_per_min": integer(), "created_at": str(), "updated_at": str(),
	}))
	addList("/api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/changes", "WorkspacePipelineRunChangesResponseV1", object(map[string]any{"path": str(), "status": str(), "additions": integer(), "deletions": integer()}))
	addList("/api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/files", "WorkspacePipelineRunFilesResponseV1", object(map[string]any{"path": str(), "size": integer(), "modified_at": str()}))

	return routes, schemas
}
