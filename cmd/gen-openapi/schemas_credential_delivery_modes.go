package main

// credentialDeliveryModeSchemaCatalog documents the credential delivery mode
// API (credentials PRD 1.0): the per-crew mode list and the admin-approved
// plaintext exception for agent delivery.
func credentialDeliveryModeSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	object := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	text := map[string]any{"type": "string"}
	mode := map[string]any{"type": "string", "enum": []string{"PROTECTED", "EXCEPTION", "REFUSED"}, "description": "PROTECTED: the value stays in the sidecar. EXCEPTION: the agent's process receives it in plaintext (admin-approved or a subscription login). REFUSED: no protected path and no exception; the run fails before decryption."}
	exceptionView := object(map[string]any{"reason": text, "approved_by": text, "approved_at": text}, "reason", "approved_by", "approved_at")
	item := object(map[string]any{
		"credential_id":      text,
		"name":               text,
		"type":               text,
		"provider":           text,
		"sensitivity":        text,
		"delivery_mode":      mode,
		"delivery_reason":    text,
		"delivery_consumers": map[string]any{"type": "array", "items": text},
		"agent_delivery_exception": map[string]any{
			"allOf":    []any{ref("CredentialAgentDeliveryExceptionView")},
			"nullable": true,
		},
	}, "credential_id", "name", "type", "provider", "sensitivity", "delivery_mode", "delivery_reason", "delivery_consumers", "agent_delivery_exception")
	schemas := map[string]any{
		"CredentialAgentDeliveryExceptionView": exceptionView,
		"CrewCredentialModeItem":               item,
		"CrewCredentialModes": object(map[string]any{
			"crew_id":        text,
			"mcp_gateway_v1": map[string]any{"type": "boolean"},
			"summary":        map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}, "description": "Count of credentials per delivery mode."},
			"credentials":    map[string]any{"type": "array", "items": ref("CrewCredentialModeItem")},
		}, "crew_id", "mcp_gateway_v1", "summary", "credentials"),
		"CredentialAgentDeliveryExceptionRequest": object(map[string]any{
			"reason": map[string]any{"type": "string", "minLength": 1, "maxLength": 1000, "description": "Why the agent must receive this credential in plaintext."},
		}, "reason"),
		"CredentialAgentDeliveryException": object(map[string]any{
			"credential_id":   text,
			"agent_delivery":  map[string]any{"type": "string", "enum": []string{"", "exception"}},
			"reason":          text,
			"approved_by":     text,
			"approved_at":     text,
			"delivery_mode":   text,
			"delivery_reason": text,
		}, "credential_id", "agent_delivery", "reason", "approved_by", "approved_at", "delivery_mode", "delivery_reason"),
	}
	routes := map[string]DomainSchema{
		"GET /api/v1/crews/{crewId}/credential-modes":                        {Response: ref("CrewCredentialModes"), SuccessStatuses: []string{"200"}},
		"PUT /api/v1/credentials/{credentialId}/agent-delivery/exception":    {Request: ref("CredentialAgentDeliveryExceptionRequest"), RequestRequired: true, Response: ref("CredentialAgentDeliveryException"), SuccessStatuses: []string{"200"}},
		"DELETE /api/v1/credentials/{credentialId}/agent-delivery/exception": {Response: ref("CredentialAgentDeliveryException"), SuccessStatuses: []string{"200"}},
	}
	return routes, schemas
}
