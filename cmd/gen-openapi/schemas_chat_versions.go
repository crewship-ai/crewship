package main

// chatVersionSchemaCatalog documents chat v5 "Answer again", the edit of the
// person's last message, the context summary read, and the read-only v5
// routes behind the agent card, attachment preview, artifacts audience and
// routine cost estimate.
func chatVersionSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	nonEmpty := func(max int) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": max}
	}
	integer := func() map[string]any { return map[string]any{"type": "integer", "minimum": 0} }
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	object := func(props map[string]any, required ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	path := func(name string) map[string]any {
		return map[string]any{"name": name, "in": "path", "required": true, "schema": map[string]any{"type": "string", "minLength": 1}}
	}
	idempotencyKey := map[string]any{
		"name": "Idempotency-Key", "in": "header", "required": true,
		"description": "Client-chosen key. A retry with the same key and body returns the first outcome and never starts a second run; keys are kept for 24 hours.",
		"schema":      map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[\\x21-\\x7e]+$"},
	}
	noStore := map[string]any{"Cache-Control": map[string]any{"description": "Not cacheable.", "schema": map[string]any{"type": "string", "enum": []string{"no-store"}}}}
	conflict := map[string]any{
		"description": "Refused; nothing was changed. reason tells the client why.",
		"content":     map[string]any{"application/json": map[string]any{"schema": ref("ChatRerunConflict")}},
	}
	base := "/api/v1/agents/{agentId}/chats/{chatId}"
	params := []map[string]any{path("agentId"), path("chatId"), idempotencyKey}

	components := map[string]any{
		"ChatAnswerAgainRequest": object(map[string]any{
			"turn_id":            map[string]any{"type": "string", "minLength": 1, "maxLength": 200, "description": "The last answer's message id or run id, or the person's last message id when it has no answer."},
			"expected_revision":  map[string]any{"type": "integer", "format": "int64", "minimum": 0, "description": "The transcript revision of the history the client shows (history and run_state revision); a different current revision answers 409 conversation_changed."},
			"native_attachments": map[string]any{"type": "boolean", "description": "Chat v5 opt-in, as on send_message."},
			"stream_reasoning":   map[string]any{"type": "boolean", "description": "Chat v5 opt-in, as on send_message."},
		}, "turn_id"),
		"ChatEditLastRequest": object(map[string]any{
			"message_id":         map[string]any{"type": "string", "minLength": 1, "maxLength": 200, "description": "The person's last message."},
			"content":            nonEmpty(262144),
			"expected_revision":  integer(),
			"native_attachments": map[string]any{"type": "boolean"},
			"stream_reasoning":   map[string]any{"type": "boolean"},
		}, "message_id", "content"),
		"ChatRerunAccepted": object(map[string]any{
			"status":                 map[string]any{"type": "string", "enum": []string{"accepted"}},
			"kind":                   map[string]any{"type": "string", "enum": []string{"answer_again", "edit_last"}},
			"run_id":                 str(),
			"trigger_message_id":     str(),
			"superseded_message_ids": map[string]any{"type": "array", "items": str()},
			"revision":               integer(),
		}, "status", "kind", "run_id", "trigger_message_id", "superseded_message_ids", "revision"),
		"ChatRerunConflict": object(map[string]any{
			"error": str(),
			"reason": map[string]any{"type": "string", "enum": []string{
				"not_last_turn", "conversation_changed", "run_active", "agent_busy",
				"unsupported_chat", "unsupported_turn", "environment_not_ready",
			}},
			"revision": integer(),
		}, "error", "reason", "revision"),
		"ChatContextSummary": object(map[string]any{
			"available":           map[string]any{"type": "boolean"},
			"run_id":              str(),
			"summarized_messages": integer(),
			"summary":             str(),
			"created_at":          map[string]any{"type": "string", "format": "date-time"},
		}, "available"),
		"AgentCard": object(map[string]any{
			"agent_id":           str(),
			"adapter":            str(),
			"model":              str(),
			"provider":           str(),
			"runtime_version":    map[string]any{"type": "string", "nullable": true, "description": "CLI version the agent's last finished run reported; null before any run reported one."},
			"runtime_version_at": map[string]any{"type": "string", "nullable": true},
			"tool_profile":       map[string]any{"type": "string", "nullable": true},
			"tools": map[string]any{"type": "array", "items": object(map[string]any{
				"name": str(), "display_name": str(), "scope": str(),
			}, "name", "display_name", "scope")},
			"memory": object(map[string]any{
				"state":           map[string]any{"type": "string", "enum": []string{"available", "empty", "unavailable"}},
				"count":           integer(),
				"last_updated_at": map[string]any{"type": "string", "nullable": true},
			}, "state", "count", "last_updated_at"),
			"skills": map[string]any{"type": "array", "items": object(map[string]any{
				"name": str(), "display_name": str(), "slug": str(), "enabled": map[string]any{"type": "boolean"},
			}, "name", "display_name", "slug", "enabled")},
		}, "agent_id", "adapter", "model", "provider", "runtime_version", "runtime_version_at", "tool_profile", "tools", "memory", "skills"),
		"ChatArtifactsAudience": object(map[string]any{
			"audience_confirmed": map[string]any{"type": "boolean", "description": "True when nobody outside the chat can read what the agent makes here (reasons is empty)."},
			"crew_name":          str(),
			"outside_readers":    map[string]any{"type": "integer", "nullable": true, "minimum": 0, "description": "Workspace members outside the chat and the crew who can open the agent's files; null when not counted."},
			"reasons": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{
				"no_crew", "too_many_members", "agent_files_workspace_readable", "page_unknown", "page_shared_beyond_chat",
			}}},
		}, "audience_confirmed", "crew_name", "outside_readers", "reasons"),
		"RoutineCostEstimate": object(map[string]any{
			"estimate_usd":  map[string]any{"type": "number", "nullable": true, "minimum": 0, "description": "Estimated cost of one run in USD; null when unknown. Redacted for callers who cannot read costs."},
			"method":        map[string]any{"type": "string", "enum": []string{"recent_runs", "agent_history", "no_model_steps", "unknown"}},
			"sample_runs":   integer(),
			"basis":         str(),
			"unknown_steps": map[string]any{"type": "array", "items": str()},
		}, "method", "sample_runs", "basis"),
	}
	query := func(name, description string) map[string]any {
		return map[string]any{"name": name, "in": "query", "required": false, "description": description, "schema": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{1,128}$"}}
	}
	rerun := func(request string) DomainSchema {
		return DomainSchema{
			Request: ref(request), RequestRequired: true, Response: ref("ChatRerunAccepted"),
			Parameters: params, SuccessStatuses: []string{"202"}, SuccessHeaders: noStore,
			StatusResponses: map[string]map[string]any{"409": conflict},
		}
	}
	return map[string]DomainSchema{
		"POST " + base + "/answer-again": rerun("ChatAnswerAgainRequest"),
		"POST " + base + "/edit-last":    rerun("ChatEditLastRequest"),
		"GET " + base + "/context-summary": {
			NoRequest: true, Response: ref("ChatContextSummary"),
			Parameters: []map[string]any{path("agentId"), path("chatId")}, SuccessStatuses: []string{"200"}, SuccessHeaders: noStore,
		},
		"GET /api/v1/agents/{agentId}/card": {
			NoRequest: true, Response: ref("AgentCard"), Parameters: []map[string]any{path("agentId")}, SuccessStatuses: []string{"200"},
		},
		"GET " + base + "/attachments/{attachmentId}": {
			NoRequest: true, Response: map[string]any{"type": "string", "format": "binary"},
			ResponseMedia: []string{"application/octet-stream", "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf", "text/plain"},
			Parameters: []map[string]any{path("agentId"), path("chatId"), path("attachmentId"),
				{"name": "version", "in": "query", "required": false, "description": "latest (default): a file saved in its Craft application downloads as its latest saved version, a Word document exported as .docx. original: the upload as it was attached.", "schema": map[string]any{"type": "string", "enum": []string{"latest", "original"}}}},
			SuccessStatuses: []string{"200"},
			SuccessHeaders: map[string]any{
				"X-Crewship-Attachment-Source":  map[string]any{"description": "Where the bytes come from: the upload, or the latest saved version of the file's Craft document.", "schema": map[string]any{"type": "string", "enum": []string{"upload", "document"}}},
				"X-Crewship-Attachment-Version": map[string]any{"description": "The document version served, when the source is document.", "schema": map[string]any{"type": "string", "pattern": "^[0-9]+$"}},
				"X-Craft-Calculation":           map[string]any{"description": "For a file opened as a Sheet: whether its formula results can be used; unchecked when that could not be found out. Absent for other files, and for an upload whose results are not in doubt.", "schema": map[string]any{"type": "string", "enum": []string{"current", "unchecked", "pending", "incomplete", "failed"}}},
			},
		},
		"GET /api/v1/chats/{chatId}/artifacts-audience": {
			NoRequest: true, Response: ref("ChatArtifactsAudience"), SuccessStatuses: []string{"200"},
			SuccessHeaders: map[string]any{"Cache-Control": map[string]any{"description": "Not cacheable.", "schema": map[string]any{"type": "string", "enum": []string{"private, no-store"}}}},
			Parameters:     []map[string]any{path("chatId"), query("page_id", "A Page the agent made in this chat; repeat for up to 10.")},
		},
		"GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/cost-estimate": {
			NoRequest: true, Response: ref("RoutineCostEstimate"), Parameters: []map[string]any{path("workspaceId"), path("slug")}, SuccessStatuses: []string{"200"},
		},
	}, components
}
