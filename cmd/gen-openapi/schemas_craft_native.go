package main

// Native Craft is a separate opt-in whole-document profile. Its admission
// header is private; generation and public request identifiers are not bearers.
func craftNativeSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	obj := func(properties map[string]any, required ...string) map[string]any {
		out := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			out["required"] = required
		}
		return out
	}
	generation := func(nullable bool) map[string]any {
		return map[string]any{"type": "string", "pattern": "^[1-9][0-9]{0,18}$", "maxLength": 19, "nullable": nullable, "description": "Canonical decimal int64 in1..9223372036854775807. Never convert to a JavaScript number."}
	}
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	holder := obj(map[string]any{"agent_id": str(), "run_id": str(), "ended": map[string]any{"type": "boolean", "description": "Only when the holder is the caller in another editor session that ended by its own signal (sessions/end). The lease is not free; acquire decides again."}, "live": map[string]any{"type": "boolean", "description": "Only when the holder is the caller in another editor session: true while its event stream is open or still opening; false when that stream closed or the session ended. A closed stream is not proof it ended: lease acquire takes it over once expires_at passes, or at once when its admission ended."}, "actor_id": str(), "display_name": str(), "kind": map[string]any{"type": "string", "enum": []string{"human", "agent"}}}, "actor_id", "display_name", "kind")
	nullableHolder := map[string]any{"allOf": []any{ref("NativeCraftHolder")}, "nullable": true}
	request := obj(map[string]any{"request_id": str(), "actor_id": str(), "display_name": str(), "kind": map[string]any{"type": "string", "enum": []string{"human"}}}, "request_id", "actor_id", "display_name", "kind")
	empty := obj(map[string]any{})
	empty["additionalProperties"] = false
	sessionRequest := obj(map[string]any{"chat_id": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{1,128}$", "description": "The caller's private chat linked to this workbook. Omit for ordinary native admission."}})
	sessionRequest["additionalProperties"] = false
	generationRequest := obj(map[string]any{"generation": generation(false)}, "generation")
	generationRequest["additionalProperties"] = false
	renewRequest := obj(map[string]any{"generation": generation(false), "agent_answer": map[string]any{"type": "string", "enum": []string{"unsaved", "saving", "keep_editing", "save_first"}, "description": "Why this editor keeps the lease an agent waits for. Written to the server log; it changes nothing."}}, "generation")
	renewRequest["additionalProperties"] = false
	handoffRequest := obj(map[string]any{"generation": generation(false), "request_id": str()}, "generation", "request_id")
	handoffRequest["additionalProperties"] = false
	acquireRequest := obj(map[string]any{"purpose": map[string]any{"type": "string", "enum": []string{"restore"}, "description": "Acquire the lease of a Sheet that cannot be edited because it could not be calculated. Only a restore or an import goes through with it."}})
	acquireRequest["additionalProperties"] = false
	schemas := map[string]any{
		"NativeCraftHolder":            holder,
		"NativeCraftRequest":           request,
		"NativeCraftEmptyRequest":      empty,
		"NativeCraftAcquireRequest":    acquireRequest,
		"NativeCraftSessionRequest":    sessionRequest,
		"NativeCraftGenerationRequest": generationRequest,
		"NativeCraftRenewRequest":      renewRequest,
		"NativeCraftHandoffRequest":    handoffRequest,
		"NativeCraftAvailability":      obj(map[string]any{"enabled": boolean(), "can_edit": boolean(), "preview_enabled": boolean(), "agents_enabled": boolean(), "agents_refusal": map[string]any{"type": "string", "enum": []string{"chat_only"}, "description": "Present when agents are on but this document cannot be handed to one: a Sheet is changed by an agent only in a chat. agents_enabled is then false."}, "applications": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string", "enum": []string{"open", "draining", "closed"}}}, "application": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}, "description": "This document's application, present when the caller may open it."}, "edit_refusal": map[string]any{"type": "string", "enum": []string{"app_draining", "app_disabled"}, "description": "Present when the caller has Edit but the instance administrator turned the application off or it is draining; can_edit is then false. The same reason lease acquire answers with."}, "server_unsupported": map[string]any{"type": "boolean", "description": "Present and true when Word and Sheet cannot run on this server's operating system at all; enabled is then false and asking again later does not help."}, "server_failed": map[string]any{"type": "boolean", "description": "Present and true when Word and Sheet could not start on this server although they run on its operating system; an administrator sees the cause in the applications list. enabled is then false."}, "editor_code": map[string]any{"type": "string"}, "editor_state": map[string]any{"type": "string", "enum": []string{"preparing", "failed", "off"}, "description": "Present while this server cannot open the document's editor: preparing while the server installs it, failed when an administrator has to finish the installation, off when an administrator turned the application off. The document itself is unchanged; ask again later. The cause is only in the instance administration."}}, "enabled", "can_edit", "preview_enabled", "agents_enabled"),
		"NativeCraftSession":           obj(map[string]any{"session_token": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$", "description": "Private mounted host admission bearer; never deliver to an iframe or local draft."}, "session_id": str(), "application_id": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}}, "page_id": str(), "realtime_sheet": boolean(), "can_write": boolean(), "generation": generation(false), "read_only_reason": map[string]any{"type": "string", "enum": []string{"results", "unconfirmed", "preview_only", "app_off", "no_access"}, "description": "Present when realtime_sheet is true and can_write is false. results and unconfirmed can pass: a new session may allow editing."}}, "session_token", "session_id", "application_id", "page_id", "realtime_sheet", "can_write"),
		"NativeCraftRenewal":           obj(map[string]any{"renewed": boolean()}, "renewed"),
		"NativeCraftSessionEnd":        obj(map[string]any{"ended": boolean()}, "ended"),
		"NativeCraftHandoffReceipt":    obj(map[string]any{"request_id": str(), "generation": generation(false)}, "request_id", "generation"),
		"NativeCraftLease":             obj(map[string]any{"realtime_sheet": boolean(), "can_stop_agent": boolean(), "holder": nullableHolder, "mine": boolean(), "generation": generation(true), "expires_at": map[string]any{"type": "string", "format": "date-time", "nullable": true}, "can_write": boolean(), "can_share": boolean(), "can_edit": boolean(), "acquired_at": map[string]any{"type": "string", "nullable": true, "description": "Currently always null: acquisition wall time is not persisted."}, "handoff_requested_kind": map[string]any{"type": "string", "nullable": true, "enum": []any{"human", nil}}, "handoff_requested_by": map[string]any{"type": "array", "items": ref("NativeCraftRequest")}}, "holder", "mine", "generation", "expires_at", "can_stop_agent", "can_write", "can_edit", "acquired_at", "handoff_requested_kind", "handoff_requested_by", "can_share"),
	}

	schemas["NativeCraftPreview"] = obj(map[string]any{"version": generation(false), "bytes": craftDocumentResponseBytes(), "applicationId": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}}, "enginePin": str(), "editorBundle": str(), "editorURL": str(), "format": map[string]any{"type": "string", "enum": []string{"xlsx", "xlsm", "native"}}, "latest": map[string]any{"type": "boolean", "description": "Set only for a crew reader of the crew's document: the bytes are the latest saved version, not a published one."}, "calculationWarning": map[string]any{"type": "string", "description": "Sheets only: results in this version may be missing or wrong."}}, "version", "bytes", "applicationId", "enginePin", "editorBundle", "editorURL")
	schemas["NativeCraftShareRequest"] = obj(map[string]any{"workspaceId": str(), "pageId": str(), "applicationId": str(), "enginePin": str(), "sessionId": str(), "generation": generation(false), "baseVersion": generation(false), "targetVersion": generation(false)}, "workspaceId", "pageId", "applicationId", "enginePin", "sessionId", "generation", "baseVersion", "targetVersion")
	schemas["NativeCraftShareRequest"].(map[string]any)["additionalProperties"] = false
	schemas["NativeCraftShareReceipt"] = obj(map[string]any{"version": generation(false), "durability": map[string]any{"type": "string", "enum": []string{"node"}}, "issuedBy": map[string]any{"type": "string", "enum": []string{"crewship"}}, "phase": map[string]any{"type": "string", "enum": []string{"shared"}}}, "version", "durability", "issuedBy", "phase")
	schemas["NativeCraftAgentAccess"] = obj(map[string]any{
		"allowed":         boolean(),
		"reason":          map[string]any{"type": "string", "enum": []string{"feature_off", "agent_policy", "not_attached", "holder_human", "engine_failed", "preview_only", "edits_off"}, "description": "Why the agent may not change this Sheet: the reason the agent itself would be told. Absent when allowed."},
		"message":         map[string]any{"type": "string", "description": "The reason as a sentence."},
		"detail":          map[string]any{"type": "string", "description": "A finer code for the caller, who may read the Sheet: workspace_flag_off, chat_not_private, not_a_sheet, not_owner, not_in_personal_space, needs_edit_in_share, no_write_access, agent_unavailable, agents_app_disabled, or an application status reason. New codes may be added."},
		"holder":          obj(map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"human", "agent"}}, "mine": map[string]any{"type": "boolean", "description": "The caller's own editor holds it."}}, "kind", "mine"),
		"max_sheets":      map[string]any{"type": "integer", "description": "How many Sheets one message may attach for the agent to change; with more it may change none."},
		"default_allowed": map[string]any{"type": "boolean", "description": "Start the consent switch on: allowed, and the Sheet came into this very chat (uploaded or attached here) or its owner gave this agent Edit in Share. It permits nothing; consent is still the sent message."},
		"head_version":    map[string]any{"type": "string", "pattern": "^[1-9][0-9]{0,17}$", "description": "The Sheet's latest confirmed revision, the one an agent would start from, allowed or not. Only for a caller who may read it (not Read or Comment grantees); absent before the first revision."},
		"saved_at":        map[string]any{"type": "string", "description": "When that revision was saved (ISO 8601 UTC)."},
		"saved_by_name":   map[string]any{"type": "string", "description": "Who saved it, named as in the version history."},

		"structural_edits_unavailable": map[string]any{"type": "boolean", "description": "True only for an allowed Sheet whose installed GridCraft profile cannot offer agents new worksheets or charts. Absence does not imply support."},

		"created_by_agent": map[string]any{"type": "boolean", "description": "This chat's agent created the document here. It may change it in every later message of the chat while edits_on; its owner turns that off and on with PUT."},
		"edits_on":         map[string]any{"type": "boolean", "description": "Only with created_by_agent: whether the agent's edits are on."},
	}, "allowed", "max_sheets", "default_allowed")
	schemas["NativeCraftAgentEditsRequest"] = obj(map[string]any{
		"chat_id": map[string]any{"type": "string", "description": "The caller's own private chat in which the agent created the document."},
		"allowed": boolean(),
	}, "chat_id", "allowed")
	schemas["NativeCraftAgentEdits"] = obj(map[string]any{
		"created_by_agent": boolean(),
		"edits_on":         boolean(),
	}, "created_by_agent", "edits_on")
	schemas["ChatArtifactReference"] = obj(map[string]any{
		"message_id":  str(),
		"page_id":     str(),
		"slug":        str(),
		"name":        str(),
		"application": map[string]any{"type": "string", "description": "The native Craft application of the page (gridcraft for a Sheet); absent for other pages."},
		"created_at":  str(),
		"source":      map[string]any{"type": "string", "enum": []string{"message", "upload", "created"}, "description": "message: a message of the chat attached the page (message_id names it). upload: a Sheet opened from a file in this chat (initialize with X-Craft-Chat) that no message has attached yet; message_id is empty. created: an agent made the page in this chat and no message has attached it; message_id is empty."},
	}, "message_id", "page_id", "slug", "name", "created_at", "source")
	schemas["ChatArtifactReferencePage"] = obj(map[string]any{
		"refs":        map[string]any{"type": "array", "items": ref("ChatArtifactReference")},
		"next_cursor": map[string]any{"type": "string", "description": "Present when more references may follow; pass it back as cursor."},
	}, "refs")
	schemas["ContentPreviewSheet"] = obj(map[string]any{
		"sheet":     map[string]any{"type": "string", "description": "The worksheet's name."},
		"rows":      map[string]any{"type": "array", "maxItems": 12, "items": map[string]any{"type": "array", "minItems": 6, "maxItems": 6, "items": str()}},
		"truncated": map[string]any{"type": "boolean", "description": "The worksheet has more rows or columns."},
	}, "sheet", "rows", "truncated")
	schemas["ContentPreviewPicture"] = obj(map[string]any{
		"media_type": map[string]any{"type": "string", "enum": []string{"image/jpeg"}},
		"content":    map[string]any{"type": "string", "format": "byte"},
		"width":      map[string]any{"type": "integer"},
		"height":     map[string]any{"type": "integer"},
		"slides":     map[string]any{"type": "integer", "description": "Only for a slide: how many can be read."},
		"hidden":     map[string]any{"type": "integer", "description": "Only for a slide: how many slides are hidden and left out."},
		"more":       map[string]any{"type": "integer", "description": "Only for a slide: how many slides are past the most that are drawn."},
	}, "media_type", "content", "width", "height")
	schemas["ContentPreview"] = obj(map[string]any{
		"state":          map[string]any{"type": "string", "enum": []string{"pending", "ready", "unsupported", "failed"}},
		"kind":           map[string]any{"type": "string", "description": "What the page is: sheet, word, pdf, cad, fig, app, dashboard or other. New kinds may be added."},
		"version":        map[string]any{"type": "string", "description": "The version this caller sees; empty when the kind has no preview."},
		"renderer":       map[string]any{"type": "string", "description": "What prepared the body, with its version, such as sheet/1."},
		"retry_after_ms": map[string]any{"type": "integer", "description": "Only while pending."},
		"body":           map[string]any{"oneOf": []any{ref("ContentPreviewSheet"), ref("ContentPreviewPicture")}, "description": "A Sheet's first cells, or a picture of a document. The body of an App is not described here."},
		"last": obj(map[string]any{
			"version": str(),
			"body":    map[string]any{"oneOf": []any{ref("ContentPreviewSheet"), ref("ContentPreviewPicture")}},
		}, "version"),
	}, "state", "kind", "version")
	schemas["NativeCraftPresenceRequest"] = obj(map[string]any{
		"client": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{8,64}$", "description": "This tab's id."},
		"leave":  map[string]any{"type": "boolean", "description": "Remove this tab at once."},
	}, "client")
	schemas["NativeCraftPresenceRequest"].(map[string]any)["additionalProperties"] = false
	schemas["NativeCraftPresencePeer"] = obj(map[string]any{
		"client":  str(),
		"user_id": map[string]any{"type": "string", "description": "The person's user id, or agent: and the agent's id."},
		"name":    map[string]any{"type": "string", "description": "The member's display name, or Workspace member; never an email. An agent's name, or Agent."},
		"color":   map[string]any{"type": "integer", "minimum": 0, "maximum": 7},
		"tabs":    map[string]any{"type": "integer", "minimum": 1},
		"kind":    map[string]any{"type": "string", "enum": []string{"human", "agent"}},
		"editing": map[string]any{"type": "boolean", "description": "Holds the edit lease now."},
	}, "client", "user_id", "name", "color", "tabs", "kind", "editing")
	schemas["NativeCraftPresence"] = obj(map[string]any{
		"peers":          map[string]any{"type": "array", "items": ref("NativeCraftPresencePeer")},
		"color":          map[string]any{"type": "integer", "minimum": 0, "maximum": 7},
		"editing":        map[string]any{"type": "boolean", "description": "The caller holds the edit lease, in this tab or another one."},
		"version":        map[string]any{"type": "string", "description": "The latest saved version, only for a caller who may read it."},
		"shared_version": map[string]any{"type": "string", "description": "The version the owner shared, when there is one."},
		"ttl_ms":         map[string]any{"type": "integer"},
		"interval_ms":    map[string]any{"type": "integer"},
	}, "peers", "color", "editing", "ttl_ms", "interval_ms")
	prefix := "/api/v1/pages/{slug}/craft"
	routes := map[string]DomainSchema{}
	schemas["CraftDocumentView"] = obj(map[string]any{
		"state":                map[string]any{"type": "string", "enum": []string{"ready", "pending", "unsupported"}},
		"version":              map[string]any{"type": "string", "description": "The saved version this caller sees."},
		"retry_after_ms":       map[string]any{"type": "integer", "description": "With pending: when to ask again."},
		"pdf":                  map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$", "description": "With ready: pass it as the pdf query parameter to get the bytes."},
		"missing":              map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}, "description": "What a drawing has and its PDF does not show, counted by kind."},
		"unchecked_dimensions": map[string]any{"type": "integer", "description": "Dimensions of a drawing whose number could not be checked, only for a caller who may read the latest version."},
	}, "state")
	routes["GET /api/v1/pages/{slug}/craft/view"] = DomainSchema{Response: ref("CraftDocumentView"), SuccessStatuses: []string{"200", "206", "304"}, NoRequest: true, StatusResponses: map[string]map[string]any{
		"200": {"description": "The state of the view, or with pdf the PDF itself", "content": map[string]any{
			"application/json": map[string]any{"schema": ref("CraftDocumentView")},
			"application/pdf":  map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}},
		}},
		"206": {"description": "Part of the PDF", "content": map[string]any{"application/pdf": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}}}},
		"304": {"description": "The caller already has this PDF"},
	}}
	routes["GET /api/v1/pages/{slug}/preview"] = DomainSchema{Response: ref("ContentPreview"), SuccessStatuses: []string{"200"}, NoRequest: true}
	routes["GET /api/v1/chats/{chatId}/artifact-refs"] = DomainSchema{Response: ref("ChatArtifactReferencePage"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"400", "401", "403", "404", "503"}, NoRequest: true, Parameters: []map[string]any{
		{"name": "chatId", "in": "path", "required": true, "schema": str()},
		{"name": "cursor", "in": "query", "schema": str()},
		{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 100}},
	}}
	add := func(method, path, req, res, status string, admission bool) {
		d := DomainSchema{Response: ref(res), SuccessStatuses: []string{status}}
		if req != "" {
			d.Request = ref(req)
			d.RequestRequired = true
		} else {
			d.NoRequest = true
		}
		if admission {
			d.Parameters = []map[string]any{{"name": "X-Craft-Session", "in": "header", "required": true, "description": "Private admission issued for this mounted original human credential and Page.", "schema": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"}}}
		}
		routes[method+" "+prefix+path] = d
	}
	add("GET", "/availability", "", "NativeCraftAvailability", "200", false)
	add("GET", "/agent-access", "", "NativeCraftAgentAccess", "200", false)
	access := routes["GET "+prefix+"/agent-access"]
	access.Parameters = []map[string]any{{"name": "chat_id", "in": "query", "required": true, "schema": map[string]any{"type": "string"}, "description": "The caller's own private chat the Sheet would be attached in."}}
	routes["GET "+prefix+"/agent-access"] = access
	add("PUT", "/agent-access", "NativeCraftAgentEditsRequest", "NativeCraftAgentEdits", "200", false)
	add("GET", "/preview", "", "NativeCraftPreview", "200", false)
	add("POST", "/document/share", "NativeCraftShareRequest", "NativeCraftShareReceipt", "200", true)
	add("POST", "/sessions", "NativeCraftSessionRequest", "NativeCraftSession", "201", false)
	add("POST", "/sessions/reauthorize", "", "NativeCraftRenewal", "200", true)
	add("POST", "/sessions/end", "", "NativeCraftSessionEnd", "200", true)
	add("POST", "/presence", "NativeCraftPresenceRequest", "NativeCraftPresence", "200", false)
	add("GET", "/lease", "", "NativeCraftLease", "200", true)
	for _, suffix := range []string{"/lease", "/lease/acquire"} {
		add("POST", suffix, "NativeCraftAcquireRequest", "NativeCraftLease", "200", true)
	}
	for _, suffix := range []string{"/lease/renew", "/lease/release"} {
		request := "NativeCraftGenerationRequest"
		if suffix == "/lease/renew" {
			request = "NativeCraftRenewRequest"
		}
		add("POST", suffix, request, "NativeCraftLease", "200", true)
	}
	add("POST", "/lease/request-handoff", "NativeCraftEmptyRequest", "NativeCraftHandoffReceipt", "201", true)
	add("POST", "/lease/handoff", "NativeCraftHandoffRequest", "NativeCraftLease", "200", true)
	add("GET", "/events", "", "NativeCraftLease", "200", true)
	d := routes["GET "+prefix+"/events"]
	d.Response = map[string]any{
		"type":        "string",
		"description": "SSE event: lease with NativeCraftLease JSON for ordinary sessions. Real-time chat workbook sessions receive sheet_agent_presence_snapshot (NativeCraftSheetPresenceSnapshot) and sheet_agent_presence (NativeCraftSheetPresence). Either mode can receive session_retired with delivery=stopped, reason=authority_changed|write_revoked and draft=retain|purge; write_revoked (always with draft=retain) means read remains and write was removed, and the client may request a fresh read admission. Generic auth failures do not imply draft purge.",
		"x-crewship-sse-event-data-schemas": map[string]any{
			"lease":                         ref("NativeCraftLease"),
			"sheet_agent_presence":          ref("NativeCraftSheetPresence"),
			"sheet_agent_presence_snapshot": ref("NativeCraftSheetPresenceSnapshot"),
		},
	}
	d.ResponseMedia = []string{"text/event-stream"}
	routes["GET "+prefix+"/events"] = d
	agentRoutes, agentSchemas := craftNativeAgentSchemaCatalog()
	for key, value := range agentRoutes {
		routes[key] = value
	}
	for key, value := range agentSchemas {
		schemas[key] = value
	}
	documentRoutes, documentSchemas := craftNativeDocumentSchemaCatalog()
	for key, value := range documentRoutes {
		routes[key] = value
	}
	for key, value := range documentSchemas {
		schemas[key] = value
	}
	addWorkbookTransfers(routes, prefix)
	return routes, schemas
}
