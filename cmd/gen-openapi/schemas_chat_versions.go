package main

// chatVersionSchemaCatalog documents chat v5 "Answer again", the edit of the
// person's last message and the context summary read.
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
	}, components
}
