package main

// DomainSchema describes the JSON contract for one operation.  The generator
// deliberately keeps this catalog separate from route discovery: handlers can
// evolve their wire types without making the route scanner grow a second,
// domain-specific parser.
type DomainSchema struct {
	// StatusResponses supplies content and headers that differ by HTTP status.
	StatusResponses map[string]map[string]any
	// NoRequest marks audited operations whose handler never consumes a body.
	NoRequest bool
	Request   map[string]any
	// RequestRequired opts an operation into a mandatory body without changing
	// the legacy optional-body contract of other operations.
	RequestRequired bool
	// Parameters adds operation-specific headers not discoverable from URL use.
	Parameters []map[string]any
	// SuccessHeaders documents headers returned by successful operations.
	SuccessHeaders map[string]any
	// RequestMedia lists the media types accepted by the request body. When
	// omitted, the generator uses application/json for backwards-compatible
	// JSON endpoints.
	RequestMedia []string
	// AdditionalRequestSchemas describes alternative encodings with a different
	// schema from the default request, keyed by media type.
	AdditionalRequestSchemas map[string]map[string]any
	Response                 map[string]any
	ResponseMedia            []string
	// SuccessStatuses replaces inferred success statuses for handlers whose
	// success path is deliberately no-content (for example DELETE → 204).
	// A non-nil slice is significant; an empty slice means no success status.
	SuccessStatuses []string
	// ErrorStatuses adds helper-produced errors that source inference cannot see.
	ErrorStatuses []string
	// ErrorMedia and ErrorResponse describe the non-2xx bodies of an
	// operation whose errors do NOT go through writeJSON. The generator
	// otherwise declares application/json with the {"error"} or RFC 7807
	// envelope for every error status, which is right for the two helpers
	// the package uses and wrong for a handler that writes http.Error —
	// text/plain, no envelope. The agent-webhook trigger is one. When
	// ErrorMedia is nil the default applies.
	ErrorMedia    []string
	ErrorResponse map[string]any
}

// DomainSchemaMap returns the audited schemas for the API's operational
// domains. Keys inside a domain are "METHOD /path" strings, using the same
// ServeMux spelling as the route scanner. The returned maps are newly built on
// every call, so callers may enrich a document without changing the catalog.
func operationalDomainSchemaCatalog() map[string]map[string]DomainSchema {
	stringSchema := func() map[string]any { return map[string]any{"type": "string"} }
	boolSchema := func() map[string]any { return map[string]any{"type": "boolean"} }
	intSchema := func() map[string]any { return map[string]any{"type": "integer"} }
	objectSchema := func(properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": properties}
	}
	arraySchema := func(items map[string]any) map[string]any {
		return map[string]any{"type": "array", "items": items}
	}
	anyObject := func() map[string]any {
		return map[string]any{"type": "object", "additionalProperties": true}
	}
	list := func(item map[string]any) map[string]any { return arraySchema(item) }
	jsonRequest := func(properties map[string]any) map[string]any {
		return objectSchema(properties)
	}
	binaryRequest := func() map[string]any {
		return map[string]any{"type": "string", "format": "binary"}
	}
	multipartRequest := func(properties map[string]any, required []string) map[string]any {
		schema := objectSchema(properties)
		schema["required"] = required
		return schema
	}
	text := func() map[string]any { return map[string]any{"type": "string"} }
	binary := func() map[string]any { return map[string]any{"type": "string", "format": "binary"} }

	cleanupResponse := objectSchema(map[string]any{"scope": stringSchema(), "state": stringSchema(), "items": arraySchema(containerCleanupStatusSchema())})
	cleanupResponse["required"] = []string{"scope", "state", "items"}
	admin := map[string]DomainSchema{
		"GET /api/v1/admin/resource-cleanup":    {Response: cleanupResponse},
		"GET /api/v1/admin/stats":               {Response: anyObject()},
		"GET /api/v1/admin/users":               {Response: list(anyObject())},
		"GET /api/v1/admin/workspaces":          {Response: list(anyObject())},
		"GET /api/v1/admin/health":              {Response: anyObject()},
		"GET /api/v1/admin/log-level":           {Response: objectSchema(map[string]any{"level": stringSchema()})},
		"PUT /api/v1/admin/log-level":           {Request: jsonRequest(map[string]any{"level": stringSchema()})},
		"GET /api/v1/admin/security-posture":    {Response: anyObject()},
		"GET /api/v1/admin/rate-limits":         {Response: list(anyObject())},
		"PUT /api/v1/admin/rate-limits/{key}":   {Request: jsonRequest(map[string]any{"limit": intSchema(), "window_seconds": intSchema()})},
		"GET /api/v1/admin/keeper/health":       {Response: anyObject()},
		"GET /api/v1/admin/keeper/config":       {Response: anyObject()},
		"PUT /api/v1/admin/keeper/config":       {Request: anyObject()},
		"GET /api/v1/admin/keeper/aux":          {Response: anyObject()},
		"GET /api/v1/admin/keeper/governance":   {Response: anyObject()},
		"PUT /api/v1/admin/keeper/governance":   {Request: anyObject()},
		"GET /api/v1/admin/users/{userId}/data": {Response: anyObject()},
		"POST /api/v1/admin/reencrypt":          {Response: objectSchema(map[string]any{"rewritten": intSchema(), "skipped": intSchema()})},
	}
	backups := map[string]DomainSchema{
		"GET /api/v1/admin/backups": {Response: list(anyObject())},
		"POST /api/v1/admin/backups": {Request: jsonRequest(map[string]any{
			"scope": stringSchema(), "scope_level": stringSchema(), "crew_id": stringSchema(),
			"passphrase": stringSchema(), "recipient": stringSchema(), "no_encrypt": boolSchema(), "output_dir": stringSchema(),
		}), Response: anyObject()},
		"GET /api/v1/admin/backups/status":   {Response: anyObject()},
		"GET /api/v1/admin/backups/metrics":  {Response: anyObject()},
		"GET /api/v1/admin/backups/inspect":  {Response: anyObject()},
		"GET /api/v1/admin/backups/verify":   {Response: anyObject()},
		"GET /api/v1/admin/backups/download": {Response: binary(), ResponseMedia: []string{"application/zstd"}},
		"POST /api/v1/admin/instance/backups/bundles/upload": {Request: binaryRequest(), RequestMedia: []string{"application/octet-stream", "application/zstd"}, Response: objectSchema(map[string]any{
			"path": stringSchema(), "scope": stringSchema(), "size_bytes": intSchema(), "format_version": intSchema(), "proof_level": intSchema(), "duplicate": boolSchema(), "conversion_required": boolSchema(),
		}), SuccessStatuses: []string{"201"}},
		"GET /api/v1/admin/instance/backups/bundles/download": {Response: binary(), ResponseMedia: []string{"application/zstd"}},
		"POST /api/v1/admin/backups/restore": {Request: jsonRequest(map[string]any{
			"path": stringSchema(), "passphrase": stringSchema(), "identity": stringSchema(),
			"as_workspace": stringSchema(), "as_crew": stringSchema(), "replace": boolSchema(), "discard_workbooks": boolSchema(), "dry_run": boolSchema(), "files_only": boolSchema(),
			"allow_plaintext_legacy": boolSchema(),
		}), Response: anyObject()},
		"POST /api/v1/admin/backups/rotate":    {Response: anyObject()},
		"POST /api/v1/admin/backups/self-test": {Response: anyObject()},
	}
	memory := map[string]DomainSchema{
		"GET /api/v1/admin/memory/stats":                 {Response: anyObject()},
		"GET /api/v1/admin/memory/versions":              {Response: list(anyObject())},
		"GET /api/v1/admin/memory/versions/{id}/content": {Response: text(), ResponseMedia: []string{"text/markdown", "application/octet-stream"}},
		"GET /api/v1/admin/memory/config":                {Response: objectSchema(map[string]any{"versions_retention_days": intSchema()})},
		"PATCH /api/v1/admin/memory/config":              {Request: jsonRequest(map[string]any{"versions_retention_days": intSchema()}), Response: objectSchema(map[string]any{"versions_retention_days": intSchema()})},
		"GET /api/v1/memory/health":                      {Response: anyObject()},
		"GET /api/v1/memory/versions":                    {Response: list(anyObject())},
		"GET /api/v1/memory/versions/{sha}":              {Response: anyObject()},
		"POST /api/v1/memory/versions/{sha}/restore":     {Response: anyObject()},
		"GET /api/v1/memory/export":                      {Response: binary(), ResponseMedia: []string{"application/zip"}},
		"POST /api/v1/memory/import":                     {Request: jsonRequest(map[string]any{"crew_id": stringSchema(), "agent_slug": stringSchema(), "documents": arraySchema(anyObject())}), Response: anyObject()},
		"POST /api/v1/memory/search/hybrid":              {Request: jsonRequest(map[string]any{"query": stringSchema(), "limit": intSchema()}), Response: list(anyObject())},
	}
	notifications := map[string]DomainSchema{
		"GET /api/v1/notification-channels":   {Response: list(anyObject())},
		"POST /api/v1/notification-channels":  {Request: anyObject(), Response: anyObject()},
		"GET /api/v1/notification-providers":  {Response: list(anyObject())},
		"GET /api/v1/notification-templates":  {Response: list(anyObject())},
		"GET /api/v1/notification-deliveries": {Response: list(anyObject())},
		"GET /api/v1/me/notification-prefs":   {Response: anyObject()},
		"PUT /api/v1/me/notification-prefs":   {Request: anyObject(), Response: anyObject()},
	}
	integrations := map[string]DomainSchema{
		"GET /api/v1/integrations":                                 {Response: list(anyObject())},
		"GET /api/v1/integrations/crews":                           {Response: list(anyObject())},
		"GET /api/v1/integrations/composio/inventory":              {Response: anyObject()},
		"GET /api/v1/integrations/composio/toolkits":               {Response: list(anyObject())},
		"GET /api/v1/integrations/composio/tools":                  {Response: list(anyObject())},
		"GET /api/v1/integrations/composio/triggers":               {Response: list(anyObject())},
		"GET /api/v1/integrations/composio/triggers/active":        {Response: list(anyObject())},
		"POST /api/v1/integrations/composio/triggers":              {Request: objectSchema(map[string]any{"slug": stringSchema(), "user_id": stringSchema(), "config": anyObject()}), Response: anyObject()},
		"POST /api/v1/integrations/composio/connect":               {Request: objectSchema(map[string]any{"toolkit": stringSchema(), "user_id": stringSchema()}), Response: objectSchema(map[string]any{"redirect_url": stringSchema(), "connected_account_id": stringSchema(), "user_id": stringSchema()})},
		"GET /api/v1/integrations/composio/accounts/{accountId}":   {Response: anyObject()},
		"GET /api/v1/integrations/composio/agents/{agentId}/bind":  {Response: list(anyObject())},
		"POST /api/v1/integrations/composio/agents/{agentId}/bind": {Request: objectSchema(map[string]any{"user_id": stringSchema(), "apps": arraySchema(anyObject()), "toolkits": arraySchema(stringSchema())}), Response: anyObject()},
		"GET /api/v1/integrations/composio/default":                {Response: anyObject()},
		"PUT /api/v1/integrations/composio/default":                {Request: objectSchema(map[string]any{"enabled": boolSchema()}), Response: anyObject()},
		"GET /api/v1/oauth/providers":                              {Response: list(anyObject())},
		"POST /api/v1/oauth/initiate":                              {Request: objectSchema(map[string]any{"provider": stringSchema(), "redirect_uri": stringSchema()}), Response: anyObject()},
		"POST /api/v1/oauth/exchange":                              {Request: objectSchema(map[string]any{"code": stringSchema(), "state": stringSchema()}), Response: anyObject()},
	}
	networkCards := array(object(map[string]any{
		"id": stringSchema(), "crew_id": stringSchema(), "crew_name": stringSchema(),
		"host": stringSchema(), "port": intSchema(), "state": stringSchema(), "can_approve": boolSchema(),
		"recipients": array(stringSchema()), "reasons": array(stringSchema()), "agent_name": stringSchema(),
		"agent_slug": stringSchema(), "attempts": intSchema(), "created_at": stringSchema(),
		"last_requested_at": stringSchema(), "approved_at": stringSchema(), "approved_by_name": stringSchema(),
	}, "id", "crew_id", "crew_name", "host", "port", "state", "can_approve", "recipients", "attempts", "created_at", "last_requested_at"))
	networkRequestWorkspace := []map[string]any{
		{"name": "workspace_id", "in": "query", "required": false, "schema": stringSchema(), "description": "Workspace ID or slug. Supply this query parameter or X-Workspace-ID. The query takes precedence."},
		{"name": "X-Workspace-ID", "in": "header", "required": false, "schema": stringSchema(), "description": "Workspace ID or slug when workspace_id is absent."},
	}
	networkRequests := map[string]DomainSchema{
		"GET /api/v1/network-requests":                {Response: networkCards},
		"GET /api/v1/crews/{crewId}/network-requests": {Response: networkCards},
		"GET /api/v1/chats/{chatId}/network-requests": {Response: networkCards},
		"POST /api/v1/chats/{chatId}/network-requests/{request}/feedback": {
			Request: map[string]any{"oneOf": []any{
				object(map[string]any{"reason": map[string]any{"type": "string", "description": "Nonblank reason, up to 2000 bytes after trimming."}, "remind": map[string]any{"type": "boolean", "enum": []bool{false}}}, "reason"),
				object(map[string]any{"remind": map[string]any{"type": "boolean", "enum": []bool{true}}, "reason": map[string]any{"type": "string", "nullable": true, "enum": []any{nil}}}, "remind"),
			}}, RequestRequired: true, SuccessStatuses: []string{"204"}, Parameters: networkRequestWorkspace,
		},
		"POST /api/v1/crews/{crewId}/network-requests/{request}/approve": {
			Request:         object(map[string]any{"source": map[string]any{"type": "string", "enum": []string{"chat", "inbox"}}}, "source"),
			RequestRequired: true,
			Parameters:      networkRequestWorkspace,
			Response: map[string]any{"allOf": []any{
				map[string]any{"$ref": "#/components/schemas/RemainingCrewUpdatedV1"},
				objectSchema(map[string]any{"warnings": array(stringSchema())}),
			}},
			ErrorStatuses: []string{"400", "403", "404", "409", "500", "503"},
		},
	}
	filesMedia := map[string]DomainSchema{
		"GET /api/v1/agents/{agentId}/files":                       {Response: list(anyObject())},
		"GET /api/v1/agents/{agentId}/files/download":              {Response: binary(), ResponseMedia: []string{"application/octet-stream"}},
		"PUT /api/v1/agents/{agentId}/files/save":                  {Request: binaryRequest(), RequestMedia: []string{"application/octet-stream"}, Response: anyObject()},
		"POST /api/v1/agents/{agentId}/chats/{chatId}/attachments": {Request: multipartRequest(map[string]any{"file": binaryRequest()}, []string{"file"}), RequestMedia: []string{"multipart/form-data"}, Response: anyObject()},
		"GET /api/v1/crews/{crewId}/files":                         {Response: list(anyObject())},
		"GET /api/v1/crews/{crewId}/home-folders": {Response: object(map[string]any{
			"folders": array(object(map[string]any{
				"path":            stringSchema(),
				"size_bytes":      map[string]any{"type": "integer", "format": "int64", "minimum": 0},
				"modified_at":     map[string]any{"type": "string", "format": "date-time"},
				"backup_excluded": boolSchema(),
			}, "path", "size_bytes", "modified_at", "backup_excluded")),
			"folders_available": boolSchema(),
			"folders_partial":   boolSchema(),
			"latest_backup": nullableObject(object(map[string]any{
				"created_at":    map[string]any{"type": "string", "format": "date-time"},
				"home_captured": boolSchema(),
			}, "created_at", "home_captured")),
			"backup_status": map[string]any{"type": "string", "enum": []string{"available", "none", "unavailable"}},
		}, "folders", "folders_available", "folders_partial", "latest_backup", "backup_status")},
		"GET /api/v1/crews/{crewId}/files/download": {Response: binary(), ResponseMedia: []string{"application/octet-stream"}},
		// Files from chats shared with the crew: named by attachment id, no chat metadata.
		"GET /api/v1/crews/{crewId}/shared-files": {Response: object(map[string]any{
			"files": array(object(map[string]any{
				"id": stringSchema(), "filename": stringSchema(), "content_type": stringSchema(),
				"size_bytes": intSchema(), "sha256": stringSchema(), "created_at": stringSchema(),
				"uploaded_by": stringSchema(),
				// can_open: the caller may open the file as a document now; false
				// until the person who shared it opened it first.
				"can_open": map[string]any{"type": "boolean"},
				"document": object(map[string]any{
					"page_id": stringSchema(), "slug": stringSchema(), "application": stringSchema(),
					"state": map[string]any{"type": "string", "enum": []string{"preparing", "ready"}},
				}, "page_id", "slug", "application", "state"),
			}, "id", "filename", "content_type", "size_bytes", "sha256", "created_at", "can_open")),
		}, "files")},
		"GET /api/v1/crews/{crewId}/shared-files/{attachmentId}": {Response: binary(), ResponseMedia: []string{"application/octet-stream"}},
		"PUT /api/v1/crews/{crewId}/files/save":                  {Request: binaryRequest(), RequestMedia: []string{"application/octet-stream"}, Response: anyObject()},
		// Crew file explorer operations (docs/specs/crew-files.md). Paths are content paths: `<crewId>/…` or `shared/…`.
		"POST /api/v1/crews/{crewId}/files/mkdir": {Request: object(map[string]any{"path": stringSchema()}, "path"), Response: anyObject()},
		"POST /api/v1/crews/{crewId}/files/move": {Request: object(map[string]any{
			"from": stringSchema(), "to": stringSchema(), "copy": boolSchema(),
		}, "from", "to"), Response: anyObject()},
		"POST /api/v1/crews/{crewId}/files/trash":                   {Request: object(map[string]any{"path": stringSchema()}, "path"), Response: anyObject()},
		"POST /api/v1/crews/{crewId}/files/trash/{trashId}/restore": {Request: object(map[string]any{"to": stringSchema()}), Response: anyObject()},
		"GET /api/v1/crews/{crewId}/files/activity": {Response: list(object(map[string]any{
			"id": stringSchema(), "action": stringSchema(), "path": stringSchema(), "to": stringSchema(),
			"actor_kind": map[string]any{"type": "string", "enum": []string{"person", "agent"}},
			"actor":      stringSchema(), "actor_name": stringSchema(), "source": stringSchema(), "run_id": stringSchema(), "at": stringSchema(),
		}, "id", "action", "path", "actor_kind", "source", "at"))},
		"GET /api/v1/crews/{crewId}/files/grants": {Response: list(object(map[string]any{
			"id": stringSchema(), "path": stringSchema(), "user_id": stringSchema(), "email": stringSchema(), "name": stringSchema(),
			"level":      map[string]any{"type": "string", "enum": []string{"viewer", "editor", "manager"}},
			"created_by": stringSchema(), "created_at": stringSchema(), "expires_at": stringSchema(),
		}, "id", "path", "user_id", "level", "created_at"))},
		"DELETE /api/v1/crews/{crewId}/files/grants/{grantId}": {SuccessStatuses: []string{"204"}},
		"GET /api/v1/crews/{crewId}/files/shared-with-me": {Response: list(object(map[string]any{
			"id": stringSchema(), "path": stringSchema(), "name": stringSchema(), "place": stringSchema(),
			"level": stringSchema(), "actions": array(stringSchema()),
		}, "id", "path", "name", "place", "level", "actions"))},
		"GET /api/v1/crews/{crewId}/files/trash": {Response: list(object(map[string]any{
			"id": stringSchema(), "name": stringSchema(), "original_path": stringSchema(), "is_dir": boolSchema(),
			"size":       map[string]any{"type": "integer", "format": "int64"},
			"deleted_by": stringSchema(), "deleted_at": stringSchema(), "actions": array(stringSchema()),
		}, "id", "name", "original_path", "is_dir", "size", "deleted_at", "actions"))},
		"DELETE /api/v1/crews/{crewId}/files/trash/{trashId}": {SuccessStatuses: []string{"204"}},
		"POST /api/v1/crews/{crewId}/files/grants": {Request: object(map[string]any{
			"path": stringSchema(), "user_id": stringSchema(),
			"level":      map[string]any{"type": "string", "enum": []string{"viewer", "editor", "manager"}},
			"expires_at": map[string]any{"type": "string", "format": "date-time"},
		}, "path", "user_id", "level"), Response: anyObject()},
		"GET /api/v1/agents/{agentId}/container-files": {Response: list(anyObject())},
		"GET /api/v1/users/{id}/avatar":                {Response: binary(), ResponseMedia: []string{"image/svg+xml"}},
		"POST /api/v1/users/me/avatar":                 {Request: binary(), Response: anyObject()},
	}
	authPublic := map[string]DomainSchema{
		"GET /api/health":                 {Response: objectSchema(map[string]any{"status": stringSchema()})},
		"GET /api/v1/system/setup-status": {Response: anyObject()},
		"GET /api/v1/auth/google/status":  {Response: objectSchema(map[string]any{"enabled": boolSchema()})},
		"POST /api/v1/bootstrap":          {Request: anyObject(), Response: anyObject()},
		"POST /api/v1/auth/signup":        {Request: objectSchema(map[string]any{"full_name": stringSchema(), "email": stringSchema(), "password": stringSchema()}), Response: anyObject()},
		"POST /api/v1/auth/forgot":        {Request: objectSchema(map[string]any{"email": stringSchema()}), Response: anyObject()},
		"POST /api/v1/auth/reset":         {Request: objectSchema(map[string]any{"token": stringSchema(), "new_password": stringSchema()}), Response: anyObject()},
		"GET /api/v1/oauth/callback":      {Response: anyObject()},
	}
	system := map[string]DomainSchema{
		"GET /api/v1/system/runtime":    {Response: anyObject()},
		"GET /api/v1/system/version":    {Response: anyObject()},
		"GET /api/v1/system/license":    {Response: anyObject()},
		"GET /api/v1/system/keeper":     {Response: anyObject()},
		"GET /api/v1/system/aux-status": {Response: anyObject()},
		"GET /api/v1/runtime/capacity":  {Response: anyObject()},
		"GET /api/v1/crewshipd":         {Response: anyObject()},
	}
	return map[string]map[string]DomainSchema{
		"networkRequests": networkRequests,
		"admin":           admin, "backups": backups, "memory": memory,
		"notifications": notifications, "integrations": integrations,
		"files-media": filesMedia, "auth-public": authPublic, "system": system,
	}
}

func containerCleanupStatusSchema() map[string]any {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	return map[string]any{"type": "object", "properties": map[string]any{
		"crew_id": str(), "scope": str(), "state": str(), "observed_at": str(), "complete": map[string]any{"type": "boolean"}, "remaining": map[string]any{"type": "integer"}, "unattributed": map[string]any{"type": "integer"}, "error": str()}, "required": []string{"crew_id", "scope", "state", "complete", "remaining", "unattributed"}}
}
