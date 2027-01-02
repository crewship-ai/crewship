package main

// GET, POST /api/v1/agents/{agentId}/chats/{chatId}/memory-saves and
// DELETE …/memory-saves/{saveId} (internal/api/chat_memory_saves.go): Chat v5
// "Remember from this chat".
func chatMemorySaveSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	dest := map[string]any{"type": "string", "enum": []string{"agent", "you", "crew"},
		"description": "agent: the agent's AGENT.md; crew: the crew's CREW.md; you: the caller's own notes for this agent (peer card), read only in chats the caller opens."}
	schemas := map[string]any{
		"ChatMemorySaveRequest": map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"operation_id", "items"},
			"properties": map[string]any{
				"operation_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 64, "description": "Idempotency key, the proposal id of the suggestion card; a retry answers with the first save."},
				"items": map[string]any{"type": "array", "minItems": 1, "maxItems": 12, "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"text", "destination"},
					"properties": map[string]any{
						"text":        map[string]any{"type": "string", "minLength": 1, "description": "One line, at most 500 characters. A line that looks like a password or key is refused (422, kind scrubber, with its index)."},
						"destination": dest,
					},
				}},
			},
		},
		"ChatMemorySave": map[string]any{
			"type":     "object",
			"required": []string{"id", "operation_id", "state", "items", "counts"},
			"properties": map[string]any{
				"id":           str(),
				"operation_id": str(),
				"state":        map[string]any{"type": "string", "enum": []string{"saved", "undone"}},
				"items": map[string]any{"type": "array", "items": map[string]any{
					"type": "object", "required": []string{"destination", "entry", "added"},
					"properties": map[string]any{
						"destination": dest,
						"entry":       str(),
						"mutation_id": str(),
						"added":       map[string]any{"type": "boolean", "description": "False for an About-you line the notes already held; Undo leaves it."},
					},
				}},
				"counts":     map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}},
				"saved_at":   map[string]any{"type": "string", "format": "date-time"},
				"undone_at":  map[string]any{"type": "string", "format": "date-time"},
				"idempotent": map[string]any{"type": "boolean"},
			},
		},
		"ChatMemorySaveList": map[string]any{
			"type":     "object",
			"required": []string{"saves"},
			"properties": map[string]any{
				"saves":         map[string]any{"type": "array", "items": ref("ChatMemorySave")},
				"last_saved_at": map[string]any{"type": "string", "format": "date-time", "description": "The newest save still in effect: the \"Since last memory update\" marker."},
			},
		},
	}
	routes := map[string]DomainSchema{
		"GET /api/v1/agents/{agentId}/chats/{chatId}/memory-saves": {
			Response: ref("ChatMemorySaveList"), SuccessStatuses: []string{"200"},
		},
		"POST /api/v1/agents/{agentId}/chats/{chatId}/memory-saves": {
			Request: ref("ChatMemorySaveRequest"), RequestRequired: true,
			Response: ref("ChatMemorySave"), SuccessStatuses: []string{"200", "201"}, ErrorStatuses: []string{"408"},
		},
		"DELETE /api/v1/agents/{agentId}/chats/{chatId}/memory-saves/{saveId}": {
			Response: ref("ChatMemorySave"), SuccessStatuses: []string{"200"},
		},
	}
	return routes, schemas
}
