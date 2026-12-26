package main

// changedElsewhereResponse documents the 409 of a write that sent `expected`.
// Other conflicts of the same route answer with `error` alone.
func changedElsewhereResponse(current map[string]any) map[string]map[string]any {
	return map[string]map[string]any{"409": {"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
		"type": "object", "required": []string{"error"},
		"properties": map[string]any{
			"error": map[string]any{"type": "string"},
			"code":  map[string]any{"type": "string", "description": "changed_elsewhere when a field named in expected changed since. Nothing was saved."},
			"current": map[string]any{
				"type": "object", "additionalProperties": false, "properties": current,
				"description": "With changed_elsewhere: what the fields that differ hold now.",
			},
		},
	}}}}}
}
