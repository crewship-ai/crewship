package main

// POST and DELETE /api/v1/agents/{agentId}/memory/entries (internal/api/memory_user_entry*.go).
func memoryEntrySchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	schemas := map[string]any{
		"MemoryEntryRequest": map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"operation_id", "text"},
			"properties": map[string]any{
				"operation_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": "Idempotency key; a retry with the same id and text adds the entry once."},
				"text":         map[string]any{"type": "string", "minLength": 1, "description": "One line, at most 500 characters; line breaks collapse to spaces."},
				"scope":        map[string]any{"type": "string", "enum": []string{"agent", "crew"}, "default": "agent"},
			},
		},
		"MemoryEntryResponse": map[string]any{
			"type":     "object",
			"required": []string{"scope", "file", "entry", "revision", "mutation_id", "idempotent"},
			"properties": map[string]any{
				"scope":       map[string]any{"type": "string", "enum": []string{"agent", "crew"}},
				"file":        map[string]any{"type": "string", "enum": []string{"AGENT.md", "CREW.md"}},
				"entry":       str(),
				"revision":    map[string]any{"type": "integer", "format": "int64"},
				"mutation_id": str(),
				"idempotent":  map[string]any{"type": "boolean"},
			},
		},
		"MemoryEntryDeleteRequest": map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"operation_id", "entry"},
			"properties": map[string]any{
				"operation_id":    map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": "Idempotency key; a retry with the same id and entry answers with the first removal, the same id with another entry is a 409 operation_conflict."},
				"entry":           map[string]any{"type": "string", "minLength": 1, "description": "The entry's text, with or without its leading '- '. The newest matching bullet outside fenced code blocks is removed; the request body is bounded at 64 KiB, not the entry."},
				"scope":           map[string]any{"type": "string", "enum": []string{"agent", "crew"}, "default": "agent"},
				"expected_sha256": map[string]any{"type": "string", "description": "The file revision the client read (memory inventory document revision); a changed file is a 409 memory_conflict."},
			},
		},
	}
	routes := map[string]DomainSchema{
		"DELETE /api/v1/agents/{agentId}/memory/entries": {
			Request: ref("MemoryEntryDeleteRequest"), RequestRequired: true,
			Response: ref("MemoryEntryResponse"), SuccessStatuses: []string{"200"},
		},
		"POST /api/v1/agents/{agentId}/memory/entries": {
			Request: ref("MemoryEntryRequest"), RequestRequired: true,
			Response: ref("MemoryEntryResponse"), SuccessStatuses: []string{"201"},
		},
	}
	return routes, schemas
}
