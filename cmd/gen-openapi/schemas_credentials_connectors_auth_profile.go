package main

// credentialsConnectorsAuthProfileSchemaCatalog is the handler-audited
// contract for the credentials, connector, MCP integration, token, and
// profile surfaces. Keep this catalog isolated so a domain change does not
// silently alter another schema contributor's file.
func credentialsConnectorsAuthProfileSchemaCatalog() (map[string]map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	nullableString := func() map[string]any { return map[string]any{"type": "string", "nullable": true} }
	// Variadic `required`, matching schemas_core.go. Without it this file's
	// schemas cannot say which properties a response always carries, so a body
	// with every field renamed validates against them — see
	// docs/specs/response-shape-contract.md.
	object := func(properties map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	array := func(items map[string]any) map[string]any { return map[string]any{"type": "array", "items": items} }
	stringMap := map[string]any{"type": "object", "additionalProperties": str()}
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	request := func(properties map[string]any, required ...string) map[string]any {
		s := object(properties)
		if len(required) != 0 {
			s["required"] = required
		}
		return s
	}
	list := func(name string) map[string]any { return array(ref(name)) }

	credential := ref("Credential")
	integration := object(map[string]any{
		"id": str(), "workspace_id": str(), "crew_id": nullableString(), "workspace_mcp_server_id": nullableString(),
		"name": str(), "display_name": str(), "transport": str(), "endpoint": nullableString(), "command": nullableString(),
		"args_json": nullableString(), "env_json": nullableString(), "config_json": nullableString(), "icon": nullableString(),
		"enabled": boolean(), "created_at": str(), "updated_at": str(), "agent_binding_count": integer(), "crew_server_count": integer(),
		"auth_status": nullableString(), "crew_name": nullableString(), "crew_slug": nullableString(),
	})
	connectorField := object(map[string]any{
		"key": str(), "label": str(), "type": str(), "required": boolean(), "default": nullableString(),
		"placeholder": nullableString(), "help": nullableString(), "choices": array(str()),
	})
	oauth := object(map[string]any{"authorization_url": str(), "token_url": str(), "scopes": array(str()), "pkce": boolean()})
	mcp := object(map[string]any{"transport": str(), "command": nullableString(), "args": array(str()), "endpoint": nullableString(), "env": stringMap})
	verify := object(map[string]any{"http": nullableString(), "sql": nullableString(), "mcp_method": nullableString()})
	docs := object(map[string]any{"setup_md": str()})
	connector := object(map[string]any{
		"id": str(), "name": str(), "description": str(), "brand": object(map[string]any{"logo": str(), "color": str()}),
		"category": str(), "auth_mode": str(), "fields": array(connectorField),
		"oauth": oauth, "mcp": mcp, "derived": stringMap, "verify": verify, "docs": docs,
	})
	profile := object(map[string]any{"id": str(), "email": str(), "full_name": nullableString(), "avatar_url": nullableString()},
		"id", "email", "full_name", "avatar_url")
	cliToken := object(map[string]any{
		"id": str(), "name": str(), "tier": str(), "token": nullableString(), "expires_at": nullableString(),
		"created_at": str(), "last_used_at": nullableString(), "revoked_at": nullableString(), "scopes": array(str()),
	})

	// credential_folders.go uses the same JSON fields for create and patch;
	// parent_id is nullable, while an omitted patch field is unchanged.
	folderFields := func() map[string]any {
		return map[string]any{
			"name":                   map[string]any{"type": "string", "minLength": 1, "maxLength": 120},
			"description":            map[string]any{"type": "string", "maxLength": 500},
			"parent_id":              nullableString(),
			"reveal_policy":          map[string]any{"type": "string", "enum": []string{"inherit", "admins", "nobody"}},
			"min_security_level":     map[string]any{"type": "integer", "minimum": 1, "maximum": 4},
			"default_security_level": map[string]any{"type": "integer", "minimum": 1, "maximum": 4},
			"remind_after_days":      map[string]any{"type": "integer", "minimum": 0, "maximum": 3650},
		}
	}
	folder := object(map[string]any{
		"id": str(), "parent_id": nullableString(), "name": str(), "description": str(),
		"reveal_policy": str(), "remind_after_days": integer(), "min_security_level": integer(),
		"default_security_level": map[string]any{"type": "integer", "nullable": true},
		"credential_count":       integer(), "created_at": str(), "updated_at": str(),
	}, "id", "parent_id", "name", "description", "reveal_policy", "remind_after_days", "min_security_level", "default_security_level", "credential_count", "created_at", "updated_at")

	components := map[string]any{
		"CredentialFolder":              folder,
		"CredentialFolderList":          array(ref("CredentialFolder")),
		"CredentialFolderCreateRequest": request(folderFields(), "name"),
		"CredentialFolderUpdateRequest": request(folderFields()),
		"CredentialRoutineDependent": object(map[string]any{
			"slug": str(), "name": str(), "type": str(),
			"resolution": map[string]any{"type": "string", "enum": []string{"would_resolve", "another_credential", "unavailable"}},
		}, "slug", "name", "type", "resolution"),
		"CredentialDependents": object(map[string]any{
			"routines":           array(ref("CredentialRoutineDependent")),
			"recorded_use":       map[string]any{"type": "string", "enum": []string{"not_attributed"}},
			"visibility_limited": boolean(), "dynamic_uses_untracked": boolean(),
		}, "routines", "recorded_use", "visibility_limited", "dynamic_uses_untracked"),
		"ConnectorListItem": object(map[string]any{"id": str(), "name": str(), "description": str(), "category": str(), "auth_mode": str(), "brand_logo": str(), "brand_color": str()},
			"id", "name", "description", "category", "auth_mode", "brand_logo", "brand_color"),
		"Connector": connector, "ConnectorList": array(ref("ConnectorListItem")),
		"Integration": integration, "IntegrationList": list("Integration"),
		"CredentialTestResponse":  object(map[string]any{"status": str(), "message": nullableString()}, "status"),
		"CredentialProbeResponse": object(map[string]any{"valid": boolean(), "status": integer(), "error": nullableString(), "supported": boolean()}, "valid", "status", "supported"),
		"CredentialRotation": object(map[string]any{"id": str(), "credential_id": str(), "grace_seconds": integer(), "rotated_at": str(), "expires_at": str(), "rotated_by": str(), "status": str(), "old_value_gone": boolean(), "cancelled_at": nullableString()},
			"id", "credential_id", "grace_seconds", "rotated_at", "expires_at", "rotated_by", "status", "old_value_gone"),
		"ConnectorVerifyRequest":   request(map[string]any{"fields": stringMap}, "fields"),
		"ConnectorVerifyResponse":  object(map[string]any{"ok": boolean(), "message": nullableString()}, "ok"),
		"ConnectorInstallRequest":  request(map[string]any{"crew_id": nullableString(), "name": nullableString(), "fields": stringMap}, "fields"),
		"ConnectorInstallResponse": object(map[string]any{"integration_id": str(), "next_step": nullableString(), "oauth_url": nullableString()}, "integration_id"),
		"AgentIntegrationBinding": object(map[string]any{
			"id": str(), "agent_id": str(), "mcp_server_id": str(), "mcp_server_scope": str(), "credential_id": nullableString(),
			"cred_type": nullableString(), "cred_header": nullableString(), "enabled": boolean(), "config_override_json": nullableString(),
			"created_at": str(), "server_name": str(), "server_display_name": str(), "credential_name": nullableString(),
			"credential_approval":    map[string]any{"type": "string", "enum": []string{"none", "approved", "legacy", "granted", "needs_admin_approval", "origin_not_approved", "not_granted"}},
			"credential_approved_by": nullableString(), "server_endpoint_origin": str(), "agent_name": str(),
		},
			"id", "agent_id", "mcp_server_id", "mcp_server_scope", "credential_id", "cred_type", "cred_header",
			"enabled", "config_override_json", "created_at", "server_name", "server_display_name", "credential_name",
			"credential_approval", "credential_approved_by", "server_endpoint_origin", "agent_name"),
		"AgentIntegrationBindingRequest": request(map[string]any{
			"mcp_server_id": str(), "mcp_server_scope": str(), "credential_id": nullableString(), "cred_type": nullableString(),
			"cred_header": nullableString(), "env_var_name": nullableString(), "enabled": map[string]any{"type": "boolean", "nullable": true}, "config_override_json": nullableString(),
		}, "mcp_server_id", "mcp_server_scope"),
		"AgentIntegrationBindingUpdateRequest": object(map[string]any{
			"credential_id": nullableString(), "cred_type": nullableString(), "cred_header": nullableString(), "env_var_name": nullableString(),
			"enabled": map[string]any{"type": "boolean", "nullable": true}, "config_override_json": nullableString(),
		}),
		"IntegrationTool": object(map[string]any{"id": str(), "tool_name": str(), "description": nullableString(), "enabled": boolean(), "created_at": str(), "updated_at": str()},
			"id", "tool_name", "description", "enabled", "created_at", "updated_at"),
		"IntegrationToolUpdateRequest": object(map[string]any{"enabled": map[string]any{"type": "boolean", "nullable": true}, "description": nullableString()}),
		"CLIToken":                     cliToken, "CLITokenList": object(map[string]any{"data": array(cliToken)}),
		"CLITokenValidateResponse": object(map[string]any{"valid": boolean(), "user_id": str(), "user_email": str()}),
		"Profile":                  profile, "ProfileUpdateRequest": request(map[string]any{"full_name": str()}, "full_name"),
		"PasswordChangeRequest":     request(map[string]any{"current_password": str(), "new_password": str()}, "current_password", "new_password"),
		"PasswordChangeResponse":    object(map[string]any{"success": boolean(), "sessions_revoked": integer()}),
		"StatusResponse":            object(map[string]any{"status": str()}),
		"BedrockAssignmentRequest":  request(map[string]any{"agent_ids": array(str()), "crew_ids": array(str()), "model": str()}, "model"),
		"BedrockAssignmentResponse": object(map[string]any{"assigned": integer(), "provider": str(), "model": str()}, "assigned", "provider", "model"),
	}

	// Request bodies for these routes are owned by schemas_request_core_resources_v2.go
	// and schemas_integrations_auth_request_bodies.go; only responses are declared here.
	credentialRoutes := map[string]DomainSchema{
		"POST /api/v1/credentials/{credentialId}/bedrock-assign": {Request: ref("BedrockAssignmentRequest"), RequestRequired: true, Response: ref("BedrockAssignmentResponse"), SuccessStatuses: []string{"200"}},
		"GET /api/v1/credential-folders":                         {Response: ref("CredentialFolderList"), SuccessStatuses: []string{"200"}},
		"POST /api/v1/credential-folders":                        {Request: ref("CredentialFolderCreateRequest"), RequestRequired: true, Response: ref("CredentialFolder"), SuccessStatuses: []string{"201"}},
		"PATCH /api/v1/credential-folders/{folderId}":            {Request: ref("CredentialFolderUpdateRequest"), RequestRequired: true, Response: ref("CredentialFolder"), SuccessStatuses: []string{"200"}},
		"DELETE /api/v1/credential-folders/{folderId}":           {SuccessStatuses: []string{"204"}},

		// Bare array by default; `?paginate=true` switches to the
		// {credentials, next_cursor, limit} envelope (credentials.go:217).
		"GET /api/v1/credentials": {Response: map[string]any{"oneOf": []any{ref("CredentialList"), ref("CredentialPage")}}}, "POST /api/v1/credentials": {Response: credential},
		"GET /api/v1/credentials/{credentialId}": {Response: credential}, "PATCH /api/v1/credentials/{credentialId}": {Response: credential},
		"GET /api/v1/credentials/{credentialId}/dependents": {Response: ref("CredentialDependents")},
		"PUT /api/v1/credentials/{credentialId}":            {Response: credential},
		"DELETE /api/v1/credentials/{credentialId}":         {Response: ref("StatusResponse")},
		"POST /api/v1/credentials/test":                     {Response: ref("CredentialProbeResponse")},
		"POST /api/v1/credentials/{credentialId}/test":      {Response: ref("CredentialProbeResponse")},
		"POST /api/v1/credentials/{credentialId}/refresh":   {Request: object(map[string]any{}), Response: ref("ProviderLoginRefreshResponse")},
		"GET /api/v1/credentials/{credentialId}/fields":     {Response: ref("CredentialFieldList")}, "POST /api/v1/credentials/{credentialId}/fields": {Response: ref("CredentialField")},
		"GET /api/v1/credentials/bindings": {Response: ref("CredentialBindingList")}, "POST /api/v1/credentials/bindings": {Response: ref("CredentialBinding")},
		"GET /api/v1/credentials/{credentialId}/rotations": {Response: array(ref("CredentialRotation"))}, "POST /api/v1/credentials/{credentialId}/rotate": {Response: ref("CredentialRotation")},
	}
	integrationRoutes := map[string]DomainSchema{
		"GET /api/v1/connectors": {Response: ref("ConnectorList")}, "GET /api/v1/connectors/{connectorId}": {Response: ref("Connector")},
		"POST /api/v1/connectors/{connectorId}/verify": {Request: ref("ConnectorVerifyRequest"), Response: ref("ConnectorVerifyResponse")}, "POST /api/v1/connectors/{connectorId}/install": {Request: ref("ConnectorInstallRequest"), Response: ref("ConnectorInstallResponse")},
		"GET /api/v1/integrations": {Response: ref("IntegrationList")}, "POST /api/v1/integrations": {Response: ref("Integration")},
		"GET /api/v1/integrations/{integrationId}": {Response: ref("Integration")}, "PATCH /api/v1/integrations/{integrationId}": {Response: ref("Integration")}, "DELETE /api/v1/integrations/{integrationId}": {Response: ref("StatusResponse")},
		"GET /api/v1/integrations/crews": {Response: ref("IntegrationList")}, "GET /api/v1/crews/{crewId}/integrations": {Response: ref("IntegrationList")}, "POST /api/v1/crews/{crewId}/integrations": {Response: ref("Integration")},
		"PATCH /api/v1/crews/{crewId}/integrations/{integrationId}": {Response: ref("Integration")}, "DELETE /api/v1/crews/{crewId}/integrations/{integrationId}": {Response: ref("StatusResponse")},
		"GET /api/v1/integrations/binding-approvals": {Response: array(ref("AgentIntegrationBinding"))},
		"GET /api/v1/agents/{agentId}/integrations":  {Response: array(ref("AgentIntegrationBinding"))}, "POST /api/v1/agents/{agentId}/integrations": {Request: ref("AgentIntegrationBindingRequest"), Response: ref("AgentIntegrationBinding")},
		"PATCH /api/v1/agents/{agentId}/integrations/{integrationId}": {Request: ref("AgentIntegrationBindingUpdateRequest"), Response: ref("AgentIntegrationBinding")}, "DELETE /api/v1/agents/{agentId}/integrations/{integrationId}": {Response: ref("StatusResponse")},
		"GET /api/v1/crews/{crewId}/integrations/{integrationId}/tools": {Response: array(ref("IntegrationTool"))}, "PATCH /api/v1/crews/{crewId}/integrations/{integrationId}/tools/{toolName}": {Request: ref("IntegrationToolUpdateRequest"), Response: ref("IntegrationTool")},
		"POST /api/v1/integrations/{integrationId}/test": {Response: ref("CredentialTestResponse")}, "POST /api/v1/crews/{crewId}/integrations/{integrationId}/test": {Response: ref("CredentialTestResponse")},
	}
	authProfileRoutes := map[string]DomainSchema{
		"POST /api/v1/auth/cli-token": {Response: ref("CLIToken")}, "GET /api/v1/auth/cli-token/validate": {Response: ref("CLITokenValidateResponse")},
		"GET /api/v1/auth/cli-tokens": {Response: ref("CLITokenList")}, "DELETE /api/v1/auth/cli-tokens/{tokenId}": {Response: ref("StatusResponse")},
		"PATCH /api/v1/users/me": {Request: ref("ProfileUpdateRequest"), Response: ref("Profile")}, "POST /api/v1/users/me/password": {Request: ref("PasswordChangeRequest"), Response: ref("PasswordChangeResponse")},
		// Both avatar mutations end in writeProfile (internal/api/users_avatar.go:171,
		// :198), so both answer with the full Profile — not {avatar_url}, and not
		// StatusResponse.
		//
		// ResponseMedia is required on BOTH, not just the POST: responseContent()
		// in main.go forces any path suffixed /avatar to image/svg+xml unless the
		// entry names its media type. The POST set it and the DELETE did not, so
		// the document described a JSON profile response as a binary SVG.
		"POST /api/v1/users/me/avatar": {Response: ref("Profile"), ResponseMedia: []string{"application/json"}}, "DELETE /api/v1/users/me/avatar": {Response: ref("Profile"), ResponseMedia: []string{"application/json"}},
		"GET /api/v1/users/{id}/avatar": {Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"image/svg+xml", "image/png", "image/jpeg", "image/webp"}},
		// Workspace logo (#3005): the profile picture's twin; set/clear answer the workspace.
		"POST /api/v1/workspaces/{workspaceId}/logo": {Response: ref("Workspace"), ResponseMedia: []string{"application/json"}}, "DELETE /api/v1/workspaces/{workspaceId}/logo": {Response: ref("Workspace"), ResponseMedia: []string{"application/json"}},
		"GET /api/v1/workspaces/{workspaceId}/logo": {Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"image/png", "image/jpeg", "image/webp"}},
	}
	return map[string]map[string]DomainSchema{"credentials": credentialRoutes, "connectors-integrations": integrationRoutes, "auth-profile": authProfileRoutes}, components
}
