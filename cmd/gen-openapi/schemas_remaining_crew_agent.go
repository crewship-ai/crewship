package main

// remainingCrewAgentSchemaCatalogV1 contains the contracts that were not part
// of the first crew/workspace read audit.  The names and fields intentionally
// mirror the small response structs and writeJSON maps in the corresponding
// handlers; this catalog is kept separate so later audits cannot silently
// change the established component names.
func remainingCrewAgentSchemaCatalogV1() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	anyObject := func() map[string]any { return map[string]any{"type": "object", "additionalProperties": true} }
	object := func(fields map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": fields}
	}
	array := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }

	components := map[string]any{}
	// access_mode is sent only to a trusted OWNER/ADMIN (the member access
	// policy read gate), so it is optional rather than required.
	components["WorkspaceMemberResponseV1"] = object(map[string]any{"id": str(), "workspace_id": str(), "user_id": str(), "role": str(), "created_at": str(), "updated_at": str(), "user": anyObject(),
		"access_mode": map[string]any{"type": "string", "enum": []string{"trusted", "restricted"}}})
	components["CrewMemberResponseV1"] = object(map[string]any{"id": str(), "crew_id": str(), "user_id": str(), "role": str(), "created_at": str(), "updated_at": str(), "user": anyObject()})
	routes := map[string]DomainSchema{}
	add := func(method, path, name string, response map[string]any) {
		components[name] = response
		routes[method+" "+path] = DomainSchema{Response: ref(name)}
	}
	addRequest := func(method, path, requestName string, request map[string]any) {
		components[requestName] = request
		schema := routes[method+" "+path]
		schema.Request = ref(requestName)
		routes[method+" "+path] = schema
	}
	action := object(map[string]any{"success": boolean(), "status": str(), "message": str()})
	addAction := func(method, path, name string) { add(method, path, name, action) }
	// A 204 has no body, so it gets no component. Declaring one would put a
	// schema in the spec for bytes the handler never writes, which is the same
	// class of untruth this catalog exists to remove.
	addNoContent := func(method, path string) {
		routes[method+" "+path] = DomainSchema{SuccessStatuses: []string{"204"}}
	}

	// Agent read subresources.
	add("GET", "/api/v1/agents/crews-status", "RemainingAgentCrewsStatusV1", object(map[string]any{"crews": array(anyObject()), "agents": array(anyObject())}))
	add("GET", "/api/v1/agent-load", "RemainingAgentLoadV1", array(anyObject()))
	add("GET", "/api/v1/agents/{agentId}/credential-bindings", "RemainingAgentCredentialBindingsV1", object(map[string]any{"agent_id": str(), "slots": array(anyObject()), "warnings": array(str())}))
	// ListCredentials writes []agentCredentialResponse (agent_credentials.go);
	// AgentCredential's required list is graded against that struct.
	routes["GET /api/v1/agents/{agentId}/credentials"] = DomainSchema{Response: ref("AgentCredentialList")}
	// #2183: mirrors agentCredentialReadinessResponse (agent_credential_readiness.go).
	// The required lists are graded against the struct's own json tags by
	// TestOpenAPIRequired_MatchesTheStructsOwnJSONTags (internal/api).
	modelCredential := object(map[string]any{
		"state":           map[string]any{"type": "string", "enum": []string{"ready", "missing", "unknown"}},
		"credential_name": str(),
		"credential_id":   str(),
		"source":          str(),
		"delivery":        str(),
		"provider":        str(),
		"login_expired":   map[string]any{"type": "boolean", "description": "The ready credential is a provider login whose access token expired and whose refresh needs a new login; runs leave it out."},
	})
	modelCredential["required"] = []string{"state"}
	readiness := object(map[string]any{
		"agent_id":         str(),
		"agent_slug":       str(),
		"adapter":          str(),
		"model_credential": modelCredential,
		"notes":            array(str()),
		"host_bound_withheld": array(object(map[string]any{
			"credential_id":   str(),
			"credential_name": str(),
			"allowed_hosts":   array(str()),
			"reason":          str(),
		})),
		"not_delivered": array(object(map[string]any{
			"credential_id":          str(),
			"credential_name":        str(),
			"requested_env_var_name": str(),
			"source":                 str(),
			"provider":               str(),
			"reason":                 str(),
		})),
		"shared_env_vars": array(object(map[string]any{
			"env_var_name": str(),
			"used":         object(map[string]any{"credential_id": str(), "credential_name": str(), "source": str()}),
			"unused":       array(object(map[string]any{"credential_id": str(), "credential_name": str(), "source": str()})),
		})),
	})
	readiness["required"] = []string{"agent_id", "agent_slug", "adapter", "model_credential", "notes", "host_bound_withheld", "not_delivered", "shared_env_vars"}
	add("GET", "/api/v1/agents/{agentId}/credential-readiness", "RemainingAgentCredentialReadinessV1", readiness)
	add("GET", "/api/v1/agents/{agentId}/debug", "RemainingAgentDebugV1", object(map[string]any{"agent_id": str(), "status": str(), "details": anyObject()}))
	add("GET", "/api/v1/agents/{agentId}/git-log", "RemainingAgentGitLogV1", object(map[string]any{"commits": array(anyObject()), "branch": str()}))
	add("GET", "/api/v1/agents/{agentId}/integrations/resolved", "RemainingAgentResolvedIntegrationsV1", object(map[string]any{"integrations": array(anyObject())}))
	add("GET", "/api/v1/agents/{agentId}/learning", "RemainingAgentLearningV1", object(map[string]any{"agent_id": str(), "enabled": boolean(), "mode": str(), "updated_at": str()}))
	approvalOwner := object(map[string]any{"agent_id": str(), "creator_known": boolean(), "user_id": nullable("string"), "user_name": nullable("string"), "user_email": nullable("string"), "set_by_user_id": nullable("string"), "set_at": nullable("string")})
	approvalOwner["required"] = []string{"agent_id", "creator_known", "user_id", "user_name", "user_email", "set_by_user_id", "set_at"}
	add("GET", "/api/v1/agents/{agentId}/approval-owner", "RemainingAgentApprovalOwnerV1", approvalOwner)
	add("GET", "/api/v1/agents/{agentId}/logs", "RemainingAgentLogsV1", object(map[string]any{"logs": array(str()), "agent_id": str()}))
	add("GET", "/api/v1/agents/{agentId}/notification-channels", "RemainingAgentNotificationChannelsV1", object(map[string]any{"channels": array(anyObject())}))
	add("GET", "/api/v1/agents/{agentId}/persona", "RemainingAgentPersonaV1", object(map[string]any{"agent_id": str(), "content": str(), "version": integer(), "created_at": str(), "updated_at": str()}))
	add("GET", "/api/v1/agents/{agentId}/persona/history", "RemainingAgentPersonaHistoryV1", object(map[string]any{"entries": array(anyObject())}))
	components["FeedbackPreferenceV1"] = object(map[string]any{"id": str(), "revision": integer(), "feedback_id": str(), "source_revision": integer(), "chat_id": str(), "message_id": str(), "reason": str(), "value": str(), "status": str(), "source_type": str()})
	add("GET", "/api/v1/agents/{agentId}/peers", "RemainingAgentPeersV1", object(map[string]any{"agent_id": str(), "peers": array(anyObject()), "preferences": array(ref("FeedbackPreferenceV1"))}))
	addNoContent("PATCH", "/api/v1/agents/{agentId}/peers/{userId}")
	addRequest("PATCH", "/api/v1/agents/{agentId}/peers/{userId}", "FeedbackPreferenceCorrectionV1", object(map[string]any{"entry_id": str(), "revision": integer(), "reason": str()}))
	add("GET", "/api/v1/agents/{agentId}/peers/{userId}", "RemainingAgentPeerV1", object(map[string]any{"agent_id": str(), "user_id": str(), "consent": boolean(), "facts": array(anyObject()), "created_at": str(), "updated_at": str()}))
	// AgentHandler.ListRuns writes []runResponse — the same row as GET /runs.
	add("GET", "/api/v1/agents/{agentId}/runs", "RemainingAgentRunsV1", array(ref("Run")))
	add("GET", "/api/v1/agents/{agentId}/skills", "RemainingAgentSkillsV1", array(anyObject()))
	add("GET", "/api/v1/agents/{agentId}/persona", "RemainingAgentPersonaV1", object(map[string]any{"agent_id": str(), "content": str(), "version": integer(), "created_at": str(), "updated_at": str()}))

	// GET /agents/{agentId}/chats is described by the chat catalog
	// (FinalChatList); the crew issue mutations by schemas_final_workflow_issues.go.

	// Workspace and crew actions return either a resource or a small status map.
	add("POST", "/api/v1/workspaces", "RemainingWorkspaceCreatedV1", ref("Workspace"))
	add("POST", "/api/v1/workspaces/{workspaceId}/members", "RemainingWorkspaceMemberCreatedV1", ref("WorkspaceMemberResponseV1"))
	add("POST", "/api/v1/workspaces/{workspaceId}/members/provision", "RemainingWorkspaceMemberProvisionedV1", object(map[string]any{"user_id": str(), "email": str(), "role": str(), "created_user": boolean(), "setup_url": str(), "expires_at": str(), "status": str(), "invitation_id": str(), "delivery": map[string]any{"type": "string", "enum": []string{"email", "administrator"}}, "contacts": array(str())}))
	add("DELETE", "/api/v1/workspaces/{workspaceId}/invitations/{invitationId}", "WorkspaceInvitationRevokedV1", object(map[string]any{"ok": boolean()}))
	add("POST", "/api/v1/workspaces/{workspaceId}/invitations", "RemainingWorkspaceInvitationCreatedV1", object(map[string]any{"status": str(), "id": str(), "email": str(), "role": str(), "approved": boolean(), "delivery": map[string]any{"type": "string", "enum": []string{"email", "administrator"}}, "contacts": array(str()), "expires_at": str(), "created_at": str()}))
	add("POST", "/api/v1/crews", "RemainingCrewCreatedV1", ref("Crew"))
	add("PATCH", "/api/v1/crews/{crewId}", "RemainingCrewUpdatedV1", ref("Crew"))
	add("PUT", "/api/v1/crews/{crewId}", "RemainingCrewReplacedV1", ref("Crew"))
	add("POST", "/api/v1/crews/{crewId}/members", "RemainingCrewMemberCreatedV1", ref("CrewMemberResponseV1"))
	add("PATCH", "/api/v1/crews/{crewId}/members/{memberId}", "RemainingCrewMemberUpdatedV1", ref("CrewMemberResponseV1"))
	add("POST", "/api/v1/crews/{crewId}/missions", "RemainingCrewMissionCreatedV1", object(map[string]any{"id": str(), "title": str(), "description": str(), "status": str(), "tasks": array(anyObject()), "created_at": str(), "updated_at": str()}))
	add("PATCH", "/api/v1/crews/{crewId}/missions/{missionId}", "RemainingCrewMissionUpdatedV1", object(map[string]any{"id": str(), "title": str(), "description": str(), "status": str(), "tasks": array(anyObject()), "created_at": str(), "updated_at": str()}))
	add("PUT", "/api/v1/crews/{crewId}/persona", "RemainingCrewPersonaUpdatedV1", ref("CrewPersonaResponseV1"))
	add("PUT", "/api/v1/crews/{crewId}/policy", "RemainingCrewPolicyUpdatedV1", ref("CrewPolicyResponseV1"))
	launchArtifact := object(map[string]any{"path": str(), "sha256": str(), "format": str()})
	launchArtifact["required"] = []string{"path", "sha256", "format"}
	tool := object(map[string]any{
		"binary": str(), "version": str(), "path": str(), "status": str(),
		"managed_path": str(), "managed_version": str(), "launch_artifact": launchArtifact,
	})
	tool["required"] = []string{"binary", "status"}
	probe := object(map[string]any{"binary": str(), "status": str()})
	probe["required"] = []string{"binary", "status"}
	qualification := object(map[string]any{"status": str(), "image_id": str(), "tools": array(probe)})
	qualification["required"] = []string{"status", "image_id", "tools"}
	inventory := object(map[string]any{"schema_version": integer(), "status": str(), "image_id": str(), "tools": array(tool), "qualification": qualification})
	inventory["nullable"] = true
	inventory["required"] = []string{"schema_version", "status", "tools"}
	requestedTool := object(map[string]any{"adapter": str(), "binary": str(), "source": str(), "selector": str(), "exact": boolean()})
	requestedTool["required"] = []string{"adapter", "binary", "source", "exact"}
	requestedTools := array(requestedTool)
	requestedTools["nullable"] = true
	toolchain := object(map[string]any{"requested": requestedTools, "built": inventory})
	toolchain["required"] = []string{"requested", "built"}
	nullableString := func() map[string]any { schema := str(); schema["nullable"] = true; return schema }
	feature := object(map[string]any{"ref": str(), "id": str(), "version": str(), "digest": str(), "pinned": boolean()})
	feature["required"] = []string{"ref", "id", "pinned"}
	features := array(feature)
	features["nullable"] = true // Stored JSON null is decoded to a nil slice.
	// The same object as CrewEnvironmentSummary on a crew.
	summaryTool := object(map[string]any{"name": str(), "version": str()})
	summaryTool["required"] = []string{"name", "version"}
	environment := object(map[string]any{"configuration_visible": boolean(), "configured": boolean(), "privileged": boolean(), "features": array(str()), "tools": array(summaryTool)})
	environment["required"] = []string{"configuration_visible", "configured", "privileged", "features", "tools"}
	provisionStatus := object(map[string]any{
		"devcontainer_config": str(), "devcontainer_config_defaulted": boolean(), "environment": environment,
		"cached_image": nullableString(), "config_hash": nullableString(),
		"toolchain": toolchain, "resolved_features": features,
		"agents_pending_restart": integer(), "status": str(),
		"step": integer(), "total": integer(), "message": str(),
		"steps": array(str()), "log_tail": array(str()),
		"started_at": str(), "completed_at": str(), "error": str(),
	})
	// ProvisionStatus builds a map: provenance and job progress are conditional,
	// while these base keys are written on every successful response.
	provisionStatus["required"] = []string{"environment", "devcontainer_config_defaulted", "cached_image", "config_hash", "toolchain", "agents_pending_restart", "status"}
	summaryCrew := object(map[string]any{"id": str(), "slug": str(), "name": str(), "error": str()})
	summaryCrew["required"] = []string{"id", "slug", "name"}
	provisionSummary := object(map[string]any{"failed": array(summaryCrew), "needs_provision": array(summaryCrew), "total": integer()})
	provisionSummary["required"] = []string{"failed", "needs_provision", "total"}
	crewBudget := object(map[string]any{"crew_id": str(), "window": str(), "limit_usd": nullable("number"), "mode": str(), "spent_usd": map[string]any{"type": "number"}, "state": str()})
	crewBudget["required"] = []string{"crew_id", "window", "limit_usd", "spent_usd", "state"}
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		add(method, "/api/v1/crews/{crewId}/budget", "CrewBudgetV1", crewBudget)
	}
	released := object(map[string]any{"id": str(), "expired_at": str(), "released": boolean()})
	released["required"] = []string{"id", "expired_at", "released"}
	add("POST", "/api/v1/agents/{agentId}/release", "AgentReleasedV1", released)
	add("GET", "/api/v1/crews/provisioning-summary", "CrewProvisioningSummaryV1", provisionSummary)
	add("GET", "/api/v1/crews/{crewId}/provision", "RemainingCrewProvisionStatusV1", provisionStatus)
	revision := object(map[string]any{"id": str(), "definition_hash": str(), "build_hash": str(), "image_id": str(), "toolchain": inventory, "created_at": str()})
	revision["required"] = []string{"id", "definition_hash", "build_hash", "image_id", "toolchain", "created_at"}
	add("GET", "/api/v1/crews/{crewId}/provision/revisions", "EnvironmentRevisionHistoryV1", object(map[string]any{"revisions": array(revision), "limit": integer()}))
	triggered := object(map[string]any{"status": str(), "message": str()})
	triggered["required"] = []string{"status", "message"}
	problem := problemSchema()
	problem["properties"].(map[string]any)["instance"] = str()
	problem["properties"].(map[string]any)["job_status"] = str()
	for path, name := range map[string]string{
		"/api/v1/crews/{crewId}/provision": "RemainingCrewProvisionTriggeredV1",
		"/api/v1/crews/{crewId}/rebuild":   "RemainingCrewRebuildTriggeredV1",
	} {
		add("POST", path, name, triggered)
		route := routes["POST "+path]
		route.SuccessStatuses = []string{"202"}
		// Middleware/role guards use {error}; admitted requests use Problem
		// Details, with job_status on conflicts. Both are application/json.
		route.ErrorMedia = []string{"application/json"}
		// Keep the union inclusive: both envelopes permit extension fields,
		// so an extended payload can legitimately satisfy both branches.
		route.ErrorResponse = map[string]any{"anyOf": []any{errorSchema(), problem}}
		routes["POST "+path] = route
	}
	add("POST", "/api/v1/crews/{crewId}/restart-agents", "RemainingCrewAgentsRestartedV1", object(map[string]any{"restarted": integer(), "runtime_removed": boolean()}))
	// #1845 crew image freshness. Given real shapes rather than the shared
	// `action` envelope, because both answers are the whole point of the
	// endpoints: a client that cannot read `behind` and `reason` off the
	// status, or `previous_digest`/`new_digest` off the refresh, has been told
	// only that something happened.
	add("GET", "/api/v1/crews/{crewId}/image-status", "RemainingCrewImageStatusV1", object(map[string]any{
		"crew_id": str(), "image": str(), "container_id": str(), "running": boolean(),
		"running_digest": str(), "resolved_digest": str(), "behind": boolean(), "reason": str(),
	}))
	add("POST", "/api/v1/crews/{crewId}/refresh-image", "RemainingCrewImageRefreshedV1", object(map[string]any{
		"crew_id": str(), "image": str(), "previous_digest": str(), "new_digest": str(),
		"container_removed": boolean(),
	}))
	// container-start gets a real shape rather than the `action` envelope
	// for the same reason refresh-image does: the caller's next step reads
	// `container_id` off it, and `notices` is how it learns the crew came
	// up WITHOUT something it declared — a fact an "ok, something
	// happened" envelope would swallow.
	add("POST", "/api/v1/crews/{crewId}/container-start", "RemainingCrewContainerStartedV1", object(map[string]any{
		"crew_id": str(), "slug": str(), "container_id": str(), "status": str(),
		"notices": array(str()),
	}))
	// Stop carries no container_id: the container it names is gone by the
	// time the caller reads the answer, so returning one would invite a
	// follow-up call against a dead id.
	add("POST", "/api/v1/crews/{crewId}/container-stop", "RemainingCrewContainerStoppedV1", object(map[string]any{
		"crew_id": str(), "slug": str(), "status": str(),
	}))

	// Agent lifecycle and subresource mutations.
	add("POST", "/api/v1/agents", "RemainingAgentCreatedV1", ref("Agent"))
	// Hire writes hireResponse (agents_hire.go) — a flat record, not an
	// {agent, status, approval_required, message} envelope. HireResponse in
	// schemas_core.go mirrors the struct and is graded against its json tags.
	routes["POST /api/v1/agents/hire"] = DomainSchema{Response: ref("HireResponse")}
	add("POST", "/api/v1/agents/{agentId}/rehire", "RemainingAgentRehiredV1", ref("Agent"))
	add("POST", "/api/v1/agents/{agentId}/approve-hire", "RemainingAgentHireApprovedV1", action)
	add("PATCH", "/api/v1/agents/{agentId}", "RemainingAgentUpdatedV1", ref("Agent"))
	// Agent DELETE also reports what happened to that agent's live runs.
	agentRuns := object(map[string]any{"state": str(), "stopped": integer(), "pending": integer(), "error": str()})
	agentRuns["required"] = []string{"state", "stopped", "pending"}
	agentDeleted := object(map[string]any{"success": boolean(), "runs": agentRuns})
	agentDeleted["required"] = []string{"success", "runs"}
	add("DELETE", "/api/v1/agents/{agentId}", "RemainingAgentDeletedV1", agentDeleted)
	add("POST", "/api/v1/agents/{agentId}/webhook-secret/rotate", "RemainingAgentWebhookSecretV1", object(map[string]any{"webhook_secret": str(), "rotated_at": str(), "previous_secret_expires_at": str()}))
	addNoContent("DELETE", "/api/v1/agents/{agentId}/webhook-secret/previous")
	addNoContent("POST", "/api/v1/agents/{agentId}/webhook-secret/confirm")
	addAction("DELETE", "/api/v1/agents/{agentId}/persona", "RemainingAgentPersonaDeletedV1")
	add("PUT", "/api/v1/agents/{agentId}/persona", "RemainingAgentPersonaUpdatedV1", ref("RemainingAgentPersonaV1"))
	add("POST", "/api/v1/agents/{agentId}/persona/suggest", "RemainingAgentPersonaSuggestionV1", object(map[string]any{"content": str(), "rationale": str()}))
	add("PATCH", "/api/v1/agents/{agentId}/learning", "RemainingAgentLearningUpdatedV1", ref("RemainingAgentLearningV1"))
	add("PUT", "/api/v1/agents/{agentId}/approval-owner", "RemainingAgentApprovalOwnerV1", approvalOwner)
	add("DELETE", "/api/v1/agents/{agentId}/approval-owner", "RemainingAgentApprovalOwnerV1", approvalOwner)
	addNoContent("DELETE", "/api/v1/agents/{agentId}/peers/{userId}")
	addAction("POST", "/api/v1/agents/{agentId}/skills", "RemainingAgentSkillAddedV1")
	addAction("DELETE", "/api/v1/agents/{agentId}/skills/{skillId}", "RemainingAgentSkillRemovedV1")
	addAction("POST", "/api/v1/agents/{agentId}/credentials", "RemainingAgentCredentialAddedV1")
	addAction("DELETE", "/api/v1/agents/{agentId}/credentials/{assignmentId}", "RemainingAgentCredentialRemovedV1")

	// Request contracts for the handlers whose bodies are not covered by the
	// older domain catalogs. Optional fields are intentionally not marked
	// required: handlers apply defaults and validate presence themselves.
	addRequest("POST", "/api/v1/workspaces/{workspaceId}/members", "RemainingWorkspaceMemberRequestV1", object(map[string]any{"user_id": str(), "role": str()}))
	// Persona content is required and must contain a non-whitespace rune.
	// This character class mirrors strings.TrimSpace (Unicode White_Space),
	// including NEL and excluding BOM; ECMAScript \s has different semantics.
	personaRequest := object(map[string]any{"content": map[string]any{
		"type": "string", "minLength": 1,
		"pattern":     "[^\\t\\n\\v\\f\\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]",
		"description": "Persona text containing at least one non-whitespace character. Use DELETE to reset a persona.",
	}})
	personaRequest["required"] = []string{"content"}
	addRequest("PUT", "/api/v1/agents/{agentId}/persona", "RemainingAgentPersonaRequestV1", personaRequest)
	approvalOwnerRequest := object(map[string]any{"user_id": map[string]any{"type": "string", "minLength": 1, "description": "An active member of the workspace."}})
	approvalOwnerRequest["required"] = []string{"user_id"}
	addRequest("PUT", "/api/v1/agents/{agentId}/approval-owner", "RemainingAgentApprovalOwnerRequestV1", approvalOwnerRequest)
	addRequest("PATCH", "/api/v1/agents/{agentId}/learning", "RemainingAgentLearningRequestV1", object(map[string]any{"enabled": boolean(), "mode": str()}))
	addRequest("PUT", "/api/v1/crews/{crewId}/persona", "RemainingCrewPersonaRequestV1", personaRequest)
	keepable := map[string]any{"type": "string", "nullable": true, "description": "Left out or null keeps the stored value. At least one of autonomy_level and behavior_mode is required."}
	crewPolicyRequest := object(map[string]any{"autonomy_level": keepable, "behavior_mode": keepable, "whole_run_approval": map[string]any{"type": "boolean", "nullable": true, "description": "Omitted or null preserves the current whole-run approval setting."}, "reason": str()})
	crewBudgetRequest := object(map[string]any{"limit_usd": map[string]any{"type": "number", "minimum": 0, "exclusiveMinimum": true, "maximum": 1e9}, "mode": map[string]any{"type": "string", "enum": []string{"soft", "hard", "tiered"}}})
	crewBudgetRequest["required"] = []string{"limit_usd"}
	addRequest("PUT", "/api/v1/crews/{crewId}/budget", "CrewBudgetRequestV1", crewBudgetRequest)
	addRequest("PUT", "/api/v1/crews/{crewId}/policy", "RemainingCrewPolicyRequestV1", crewPolicyRequest)

	// Remaining subroute actions. These handlers deliberately return compact
	// maps (or a file/task envelope), rather than the parent resource.
	add("GET", "/api/v1/crewshipd", "RemainingCrewshipdStatusV1", object(map[string]any{"status": str(), "version": str(), "message": str()}))
	// The chat attachment triple. The upload's response was catalogued as
	// {id,name,content_type,size,url}; the handler has never answered that —
	// it answers {filename,size,path,agent_path}, and that shape is a contract
	// the composer decodes, so the spec is corrected to it here.
	//
	// `path` is the reference the message names
	// (attachments/<chatId>/<attachmentId>/<filename>). `storage` says where
	// the bytes are: "blob" (outside every container; `agent_path` is empty and
	// the agent reads it by id) or "output" (uploaded before the blob store;
	// `agent_path` is the file inside the container). The list adds the row's
	// own identity and checksum, which is what the delete takes.
	// audience was added for crew sharing: audience.kind is "chat" (the chat's
	// audience) or "crew" (with crew_id), as stored.
	// modified_at, modified_by_name and current_size_bytes appear only once the
	// file was saved in its Craft application (a version after the upload);
	// current_size_bytes is left out when the saved form is the application's
	// own model rather than the file.
	attachmentStorage := map[string]any{"type": "string", "enum": []string{"output", "blob"}}
	add("POST", "/api/v1/agents/{agentId}/chats/{chatId}/attachments", "RemainingAgentAttachmentV1", object(map[string]any{"id": str(), "filename": str(), "size": integer(), "path": str(), "agent_path": str(), "storage": attachmentStorage, "audience": object(map[string]any{"kind": str(), "crew_id": str()})}))
	add("GET", "/api/v1/agents/{agentId}/chats/{chatId}/attachments", "RemainingAgentAttachmentListV1", array(object(map[string]any{
		"id": str(), "workspace_id": str(), "owner_type": str(), "owner_id": str(),
		"filename": str(), "content_type": str(), "size_bytes": integer(), "sha256": str(),
		"uploaded_by_user_id": str(), "uploaded_by_agent_id": str(), "uploaded_by_name": str(),
		"created_at": str(), "path": str(), "agent_path": str(), "storage": attachmentStorage,
		"modified_at": str(), "modified_by_name": str(), "current_size_bytes": integer(),
	})))
	// One chat's folder: a file by its path in the run that made it (rel_path),
	// with the older files of that path as versions, newest first.
	chatFile := func(extra map[string]any) map[string]any {
		props := map[string]any{
			"id": str(), "path": str(), "rel_path": str(), "name": str(), "size": integer(),
			"mod_time": str(), "etag": str(), "place": str(), "actions": array(str()),
		}
		required := []string{"id", "path", "rel_path", "name", "size", "mod_time", "place", "actions"}
		for key, value := range extra {
			props[key] = value
			required = append(required, key)
		}
		schema := object(props)
		schema["required"] = required
		return schema
	}
	chatFiles := object(map[string]any{
		"files": array(chatFile(map[string]any{"versions": array(chatFile(nil))})), "truncated": boolean(),
	})
	chatFiles["required"] = []string{"files", "truncated"}
	add("GET", "/api/v1/agents/{agentId}/chats/{chatId}/files", "RemainingAgentChatFilesV1", chatFiles)
	addNoContent("DELETE", "/api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}")
	add("PUT", "/api/v1/agents/{agentId}/files/save", "RemainingAgentFileSavedV1", object(map[string]any{"path": str(), "saved": boolean(), "message": str()}))
	// Stop answers {id, status: "STOPPED", outcome} (#2879): outcome is
	// "stopped" when the request ended a run, "stopped_command_may_finish" when a
	// command of that run may still finish, "already_stopped" when nothing
	// was running. A refusal is 502 {error, code} with code
	// stop_refused, stop_unsupported, stop_not_confirmed or runtime_unavailable (internal/api/proxy.go).
	agentStopped := object(map[string]any{
		"id":      str(),
		"status":  str(),
		"outcome": map[string]any{"type": "string", "enum": []string{"stopped", "stopped_command_may_finish", "already_stopped"}},
	})
	agentStopped["required"] = []string{"id", "status", "outcome"}
	add("POST", "/api/v1/agents/{agentId}/stop", "RemainingAgentStoppedV1", agentStopped)
	assignmentStopped := object(map[string]any{"id": str(), "status": str(), "stopping": boolean()})
	assignmentStopped["required"] = []string{"id", "status", "stopping"}
	add("POST", "/api/v1/assignments/{assignmentId}/stop", "AssignmentStopV1", assignmentStopped)
	handedWork := object(map[string]any{
		"id": str(), "agent_id": str(), "agent_name": str(), "agent_slug": str(),
		"status":   map[string]any{"type": "string", "enum": []string{"PENDING", "QUEUED", "RUNNING"}},
		"stopping": boolean(), "identifier": str(), "crew_id": str(), "can_stop": boolean(),
	})
	handedWork["required"] = []string{"id", "agent_id", "agent_name", "agent_slug", "status", "stopping", "can_stop"}
	handedWorkList := object(map[string]any{"items": map[string]any{"type": "array", "items": handedWork}})
	handedWorkList["required"] = []string{"items"}
	add("GET", "/api/v1/chats/{chatId}/handed-work", "ChatHandedWorkV1", handedWorkList)
	// Crew DELETE answers its own envelope, not the generic action: the
	// explicit sidecar teardown outcome, the auto-managed service credentials
	// removed with the crew (#2771), and the container cleanup observation.
	crewDeleted := object(map[string]any{
		"success":             boolean(),
		"sidecar_teardown":    object(map[string]any{"status": str(), "reason": str()}),
		"removed_credentials": array(str()),
		"cleanup":             containerCleanupStatusSchema(),
	})
	crewDeleted["required"] = []string{"success", "sidecar_teardown", "removed_credentials", "cleanup"}
	add("DELETE", "/api/v1/crews/{crewId}", "RemainingCrewDeletedV1", crewDeleted)
	addAction("POST", "/api/v1/crews/{crewId}/apply-avatar-style", "RemainingCrewAvatarStyleAppliedV1")
	add("DELETE", "/api/v1/crews/{crewId}/files/delete", "RemainingCrewFileDeletedV1", object(map[string]any{"path": str(), "deleted": boolean(), "message": str()}))
	add("PUT", "/api/v1/crews/{crewId}/files/save", "RemainingCrewFileSavedV1", object(map[string]any{"path": str(), "saved": boolean(), "message": str()}))
	addAction("POST", "/api/v1/crews/{crewId}/integrations/{integrationId}/tools/refresh", "RemainingCrewToolsRefreshedV1")
	addAction("DELETE", "/api/v1/crews/{crewId}/issues/{identifier}", "RemainingCrewIssueDeletedV1")
	addAction("DELETE", "/api/v1/crews/{crewId}/members/{memberId}", "RemainingCrewMemberDeletedV1")
	addAction("DELETE", "/api/v1/crews/{crewId}/missions/{missionId}", "RemainingCrewMissionDeletedV1")
	addAction("POST", "/api/v1/crews/{crewId}/missions/{missionId}/clone", "RemainingCrewMissionClonedV1")
	addAction("POST", "/api/v1/crews/{crewId}/missions/{missionId}/restart", "RemainingCrewMissionRestartedV1")
	addAction("POST", "/api/v1/crews/{crewId}/missions/{missionId}/resume", "RemainingCrewMissionResumedV1")
	addAction("POST", "/api/v1/crews/{crewId}/missions/{missionId}/start", "RemainingCrewMissionStartedV1")
	add("POST", "/api/v1/crews/{crewId}/missions/{missionId}/tasks", "RemainingCrewMissionTaskCreatedV1", object(map[string]any{"id": str(), "mission_id": str(), "title": str(), "status": str(), "created_at": str()}))
	add("PATCH", "/api/v1/crews/{crewId}/missions/{missionId}/tasks/{taskId}", "RemainingCrewMissionTaskUpdatedV1", object(map[string]any{"id": str(), "mission_id": str(), "title": str(), "status": str(), "updated_at": str()}))
	addAction("DELETE", "/api/v1/crews/{crewId}/persona", "RemainingCrewPersonaDeletedV1")
	addAction("POST", "/api/v1/crews/{crewId}/port-expose/{id}/revoke", "RemainingCrewPortRevokedV1")
	addAction("DELETE", "/api/v1/workspaces/{workspaceId}", "RemainingWorkspaceDeletedV1")
	add("PATCH", "/api/v1/workspaces/{workspaceId}", "RemainingWorkspaceUpdatedV1", ref("Workspace"))
	addAction("DELETE", "/api/v1/workspaces/{workspaceId}/members/{memberId}", "RemainingWorkspaceMemberDeletedV1")
	addAction("PATCH", "/api/v1/workspaces/{workspaceId}/members/{memberId}", "RemainingWorkspaceMemberRoleUpdatedV1")
	addAction("PATCH", "/api/v1/workspaces/{workspaceId}/members/{memberId}/capabilities", "RemainingWorkspaceMemberCapabilitiesUpdatedV1")

	// The one response that carries a waitpoint callback secret (#1910): it is
	// minted here, shown once, and never listed or readable again.
	components["WorkflowWaitpointCallbackTokenMintedV1"] = object(map[string]any{"token": str(), "callback_url": str(), "rotated": boolean()})
	routes["POST /api/v1/workspaces/{workspaceId}/pipelines/waitpoints/{token}/callback-token"] = DomainSchema{NoRequest: true, Response: ref("WorkflowWaitpointCallbackTokenMintedV1"), SuccessStatuses: []string{"201"}}

	decided := object(map[string]any{
		"ok": boolean(), "approved": boolean(),
		"queue_paused": map[string]any{"type": "boolean", "description": "Sent only as true, and only for an approved run: it stays parked until an administrator resumes the queue."},
	})
	decided["required"] = []string{"ok", "approved"}
	add("POST", "/api/v1/workspaces/{workspaceId}/pipelines/waitpoints/{token}/approve", "WorkflowWaitpointDecidedV1", decided)

	tags := array(str())
	tags["nullable"] = true
	tagReceipt := object(map[string]any{
		"created": map[string]any{"type": "boolean", "description": "Whether this request added at least one new tag."},
		"tags":    tags,
	})
	tagReceipt["required"] = []string{"created", "tags"}
	add("PUT", "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/tags", "RoutineTagReceiptV1", tagReceipt)

	// The exact payloads for these pipeline subroutes are versioned by the
	// pipeline handlers. Keeping named object contracts here documents their
	// stable response envelope and prevents a silent generic fallback.
	for _, route := range []string{
		"PATCH /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/metadata",
		"POST /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/signal",
		"POST /api/v1/workspaces/{workspaceId}/pipeline-schedules",
		"DELETE /api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}",
		"PATCH /api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}",
		"POST /api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}/run",
		"POST /api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}/activate",
		"DELETE /api/v1/workspaces/{workspaceId}/pipeline-webhooks/{webhookId}",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/import",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/pending/{pendingId}/cancel",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/runs/{runId}/cancel",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/save",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/test_run",
		"DELETE /api/v1/workspaces/{workspaceId}/pipelines/{slug}",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/approve",
		"PATCH /api/v1/workspaces/{workspaceId}/pipelines/{slug}/budget",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/disable",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/enable",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/reject",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/rollback",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run_batch",
		"DELETE /api/v1/workspaces/{workspaceId}/pipelines/{slug}/state",
		"DELETE /api/v1/workspaces/{workspaceId}/pipelines/{slug}/state/{key}",
		"PUT /api/v1/workspaces/{workspaceId}/pipelines/{slug}/state/{key}",
		"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/step_run",
		"DELETE /api/v1/workspaces/{workspaceId}/pipelines/{slug}/steps/{stepId}/override",
		"PUT /api/v1/workspaces/{workspaceId}/pipelines/{slug}/steps/{stepId}/override",
		"DELETE /api/v1/workspaces/{workspaceId}/pipelines/{slug}/tags/{tag}",
		"POST /api/v1/workspaces/{workspaceId}/skills/bulk-import",
		"POST /api/v1/workspaces/{workspaceId}/skills/import",
		"DELETE /api/v1/workspaces/{workspaceId}/skills/{skillId}",
		"POST /api/v1/workspaces/{workspaceId}/skills/{skillId}/archive",
		"POST /api/v1/workspaces/{workspaceId}/skills/{skillId}/restore",
	} {
		method, path, name := splitSchemaRouteName(route)
		add(method, path, "Remaining"+name+"V1", action)
	}

	// Topic-scoped signal delivery is deliberately NOT folded into the
	// action envelope above: the answer to "deliver this event" is which
	// runs it reached, and a generic {success, status, message} would drop
	// exactly the part a caller acts on. delivered=0 is a success, so the
	// count is the only way to tell "nobody was listening" from "two runs
	// resumed".
	add("POST", "/api/v1/workspaces/{workspaceId}/signals", "RemainingWorkspaceTopicSignalV1",
		object(map[string]any{
			"ok": boolean(), "delivered": integer(), "run_ids": array(str()), "truncated": boolean(),
		}))
	addRequest("POST", "/api/v1/workspaces/{workspaceId}/signals", "RemainingWorkspaceTopicSignalRequestV1",
		object(map[string]any{"event_type": str(), "payload": str()}))

	return routes, components
}

func splitSchemaRouteName(route string) (method, path, name string) {
	for i := 0; i < len(route); i++ {
		if route[i] == ' ' {
			method, path = route[:i], route[i+1:]
			break
		}
	}
	name = "PipelineAction"
	for _, part := range []string{"workspaces", "pipeline-runs", "pipeline-schedules", "pipeline-webhooks", "pipelines", "skills"} {
		if len(path) > 0 && containsSchemaPart(path, part) {
			name = part
			break
		}
	}
	return method, path, name
}

func containsSchemaPart(path, part string) bool {
	for i := 0; i+len(part) <= len(path); i++ {
		if path[i:i+len(part)] == part && (i == 0 || path[i-1] == '/') && (i+len(part) == len(path) || path[i+len(part)] == '/') {
			return true
		}
	}
	return false
}
