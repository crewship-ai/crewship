package main

// restrictedWorkflowSchemaCatalog describes the private queue projection. The
// ordinary run route also accepts its historical trusted request contract.
func restrictedWorkflowSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	ref := func(n string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + n} }
	arr := func(s map[string]any) map[string]any { return map[string]any{"type": "array", "items": s} }
	obj := func(p map[string]any, required ...string) map[string]any {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": p}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	state := map[string]any{"type": "string", "enum": []string{"pending", "running", "completed", "failed"}}
	components := map[string]any{
		"RestrictedWorkflowRunRequest": obj(map[string]any{"inputs": map[string]any{"type": "object", "additionalProperties": true}, "expected_definition_hash": str(), "expected_execution_hash": str(), "delay_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 86400}}),
		"RestrictedWorkflowReceipt":    obj(map[string]any{"run_id": str(), "chat_id": str(), "status": state, "restricted": map[string]any{"type": "boolean", "enum": []bool{true}}, "status_url": str()}, "run_id", "chat_id", "status", "restricted", "status_url"),
		"RestrictedWorkflowResult":     obj(map[string]any{"run_id": str(), "status": state, "step_outputs": map[string]any{"type": "object", "additionalProperties": str()}, "created_at": map[string]any{"type": "string", "format": "date-time"}}, "run_id", "status", "step_outputs", "created_at"),
		"RestrictedRoutineInput":       obj(map[string]any{"name": str(), "type": map[string]any{"type": "string", "enum": []string{"string", "number", "boolean"}}, "required": map[string]any{"type": "boolean"}}, "name", "type", "required"),
		"RestrictedRoutine":            obj(map[string]any{"slug": str(), "name": str(), "definition_hash": str(), "execution_hash": str(), "inputs": arr(ref("RestrictedRoutineInput"))}, "slug", "name", "definition_hash", "execution_hash", "inputs"),
	}

	libraryProperties := map[string]any{"id": str(), "slug": str(), "name": str(), "status": str(), "can_view": map[string]any{"type": "boolean"}, "can_edit": map[string]any{"type": "boolean"}, "can_results": map[string]any{"type": "boolean"}, "can_run": map[string]any{"type": "boolean"}, "runtime_ready": map[string]any{"type": "boolean"}}
	libraryRequired := []string{"id", "slug", "name", "status", "can_view", "can_edit", "can_results", "can_run", "runtime_ready"}
	components["RestrictedRoutineLibraryItem"] = obj(libraryProperties, libraryRequired...)
	detailProperties := map[string]any{}
	for key, value := range libraryProperties {
		detailProperties[key] = value
	}
	detailProperties["definition"] = map[string]any{"type": "object", "additionalProperties": true}
	detailProperties["definition_hash"] = str()
	detailProperties["version"] = map[string]any{"type": "integer"}
	components["RestrictedRoutineDefinition"] = obj(detailProperties, append(libraryRequired, "definition", "definition_hash", "version")...)

	runProperties := map[string]any{"run_id": str(), "routine_id": str(), "status": str(), "mode": str(), "started_at": str(), "ended_at": map[string]any{"type": "string", "nullable": true}}
	runRequired := []string{"run_id", "routine_id", "status", "mode", "started_at", "ended_at"}
	components["SharedRoutineRun"] = obj(runProperties, runRequired...)
	resultProperties := map[string]any{}
	for key, value := range runProperties {
		resultProperties[key] = value
	}
	resultProperties["output"] = map[string]any{"type": "string", "nullable": true}
	resultProperties["step_outputs"] = map[string]any{"type": "object", "additionalProperties": str()}
	components["SharedRoutineRunResult"] = obj(resultProperties, append(runRequired, "output", "step_outputs")...)

	draftProperties := map[string]any{"draft_id": str(), "revision": map[string]any{"type": "integer", "minimum": 0}, "base_revision": map[string]any{"type": "integer", "minimum": 0}, "name": str(), "description": str(), "definition": map[string]any{"type": "object", "additionalProperties": true}}
	draftRequired := []string{"draft_id", "revision", "base_revision", "name", "description", "definition"}
	components["RestrictedRoutineDraftRequest"] = obj(draftProperties, draftRequired...)
	draftResponse := map[string]any{}
	for key, value := range draftProperties {
		draftResponse[key] = value
	}
	draftResponse["can_edit"] = map[string]any{"type": "boolean"}
	draftResponse["can_publish"] = map[string]any{"type": "boolean", "description": "Current Publish permission with View, Edit and token scope; the publication endpoint rechecks authority and the exact saved revision."}
	components["RestrictedRoutineDraft"] = obj(draftResponse, append(draftRequired, "can_edit", "can_publish")...)

	positiveRevision := func() map[string]any { return map[string]any{"type": "integer", "minimum": 1} }
	components["RestrictedRoutinePublicationError"] = errorSchema()
	components["RestrictedRoutinePublicationRequest"] = obj(map[string]any{"draft_id": map[string]any{"type": "string", "minLength": 1}, "revision": positiveRevision(), "base_revision": positiveRevision()}, "draft_id", "revision", "base_revision")
	components["RestrictedRoutinePublicationValidation"] = obj(map[string]any{"valid": map[string]any{"type": "boolean", "enum": []bool{true}}, "scope": map[string]any{"type": "string", "enum": []string{"structure_only"}}}, "valid", "scope")
	components["RestrictedRoutinePublication"] = obj(map[string]any{"id": str(), "version": positiveRevision(), "publication_revision": positiveRevision()}, "id", "version", "publication_revision")
	components["RestrictedRoutineUnpublication"] = obj(map[string]any{"id": str(), "version": positiveRevision(), "withdrawn_at": map[string]any{"type": "string", "format": "date-time"}}, "id", "version", "withdrawn_at")

	components["RestrictedPageInput"] = obj(map[string]any{"name": str(), "label": str(), "type": map[string]any{"type": "string", "enum": []string{"text", "textarea", "number", "boolean", "select"}}, "required": map[string]any{"type": "boolean"}, "options": arr(str())}, "name", "type", "required")
	components["RestrictedPageConfirmation"] = obj(map[string]any{"title": str(), "body": str(), "confirm_label": str(), "cancel_label": str()}, "title", "body")
	components["RestrictedPageAction"] = obj(map[string]any{"intent_hash": str(), "panel_id": str(), "id": str(), "label": str(), "inputs": arr(ref("RestrictedPageInput")), "confirm": ref("RestrictedPageConfirmation")}, "intent_hash", "panel_id", "id", "label", "inputs")
	components["RestrictedPage"] = obj(map[string]any{"id": str(), "slug": str(), "name": str(), "publication": map[string]any{"type": "integer", "minimum": 1}, "shared_version": map[string]any{"type": "integer", "minimum": 1}, "actions": arr(ref("RestrictedPageAction"))}, "id", "slug", "name", "actions")
	prefix := "/api/v1/workspaces/{workspaceId}/"
	routes := map[string]DomainSchema{
		"GET " + prefix + "restricted-routines":             {Response: arr(ref("RestrictedRoutine")), SuccessStatuses: []string{"200"}, SuccessHeaders: map[string]any{"X-Total-Count": map[string]any{"description": "Number of currently authorized routines", "schema": map[string]any{"type": "integer", "minimum": 0}}}},
		"GET " + prefix + "restricted-routine-runs":         {Response: arr(ref("RestrictedWorkflowResult")), SuccessStatuses: []string{"200"}},
		"GET " + prefix + "restricted-routine-runs/{runId}": {Response: ref("RestrictedWorkflowResult"), SuccessStatuses: []string{"200"}},
	}

	routes["GET "+prefix+"restricted-routine-library"] = DomainSchema{Response: arr(ref("RestrictedRoutineLibraryItem")), SuccessStatuses: []string{"200"}}
	routes["GET "+prefix+"restricted-routine-library/{routineId}"] = DomainSchema{Response: ref("RestrictedRoutineDefinition"), SuccessStatuses: []string{"200"}}
	routes["GET "+prefix+"restricted-routine-library/{routineId}/runs"] = DomainSchema{Response: arr(ref("SharedRoutineRun")), SuccessStatuses: []string{"200"}, SuccessHeaders: map[string]any{"X-Total-Count": map[string]any{"description": "Runs visible within the shared routine and inherited origin audiences, before pagination", "schema": map[string]any{"type": "integer", "minimum": 0}}}, Parameters: []map[string]any{
		{"name": "limit", "in": "query", "required": false, "schema": map[string]any{"type": "integer", "minimum": 1, "maximum": 500, "default": 100}},
		{"name": "offset", "in": "query", "required": false, "schema": map[string]any{"type": "integer", "minimum": 0, "maximum": 1000000, "default": 0}},
	}}
	routes["GET "+prefix+"restricted-routine-library/{routineId}/runs/{runId}"] = DomainSchema{Response: ref("SharedRoutineRunResult"), SuccessStatuses: []string{"200"}}
	routes["GET "+prefix+"restricted-routine-library/{routineId}/draft"] = DomainSchema{Response: ref("RestrictedRoutineDraft"), SuccessStatuses: []string{"200"}}
	routes["PUT "+prefix+"restricted-routine-library/{routineId}/draft"] = DomainSchema{RequestRequired: true, Request: ref("RestrictedRoutineDraftRequest"), Response: ref("RestrictedRoutineDraft"), SuccessStatuses: []string{"200"}}
	routes["POST "+prefix+"restricted-routine-library/{routineId}/draft/validate"] = DomainSchema{RequestRequired: true, Request: ref("RestrictedRoutinePublicationRequest"), Response: ref("RestrictedRoutinePublicationValidation"), SuccessStatuses: []string{"200"}, ErrorMedia: []string{"application/json"}, ErrorResponse: ref("RestrictedRoutinePublicationError")}
	routes["POST "+prefix+"restricted-routine-library/{routineId}/unpublish"] = DomainSchema{NoRequest: true, Response: ref("RestrictedRoutineUnpublication"), SuccessStatuses: []string{"200"}, ErrorMedia: []string{"application/json"}, ErrorResponse: ref("RestrictedRoutinePublicationError")}
	routes["POST "+prefix+"restricted-routine-library/{routineId}/draft/publish"] = DomainSchema{RequestRequired: true, Request: ref("RestrictedRoutinePublicationRequest"), Response: ref("RestrictedRoutinePublication"), SuccessStatuses: []string{"200"}, ErrorMedia: []string{"application/json"}, ErrorResponse: ref("RestrictedRoutinePublicationError")}
	routes["GET "+prefix+"restricted-pages"] = DomainSchema{Response: arr(ref("RestrictedPage")), SuccessStatuses: []string{"200"}, SuccessHeaders: map[string]any{
		"X-Total-Count":            map[string]any{"description": "Number of distinct Pages with authorized actions or requested named shares", "schema": map[string]any{"type": "integer", "minimum": 0}},
		"X-Crewship-Action-Status": map[string]any{"description": "Present when named shares are available but authorized actions require a missing runtime", "schema": map[string]any{"type": "string", "enum": []string{"restricted_runtime_unavailable"}}},
	}}
	// Reuse the existing route's trusted response rather than narrowing its
	// behavior when the authenticated member uses the trusted execution mode.
	trustedRoutes, _ := remainingCrewAgentSchemaCatalogV1()
	trusted := trustedRoutes["POST "+prefix+"pipelines/{slug}/run"]
	responses := []any{ref("RestrictedWorkflowReceipt")}
	if trusted.Response != nil {
		responses = append(responses, trusted.Response)
	}
	routes["POST "+prefix+"pipelines/{slug}/run"] = DomainSchema{Request: map[string]any{"anyOf": []any{ref("WorkflowPipelineRunRequest"), ref("RestrictedWorkflowRunRequest")}}, Response: map[string]any{"anyOf": responses}, SuccessStatuses: []string{"202"}}

	components["RestrictedPageWorkflowReceipt"] = obj(map[string]any{"pending_id": str(), "run_id": str(), "status": state, "deduped": map[string]any{"type": "boolean"}, "coalesced": map[string]any{"type": "boolean"}, "routine": str(), "panel": str(), "action": str(), "restricted": map[string]any{"type": "boolean", "enum": []bool{true}}, "status_url": str()}, "pending_id", "run_id", "status", "deduped", "coalesced", "routine", "panel", "action", "restricted", "status_url")
	components["RestrictedPageWorkflowStatus"] = obj(map[string]any{"pending_id": str(), "run_id": str(), "pending_status": state, "run_status": state, "restricted": map[string]any{"type": "boolean", "enum": []bool{true}}, "routine_revision_pinned": map[string]any{"type": "boolean", "enum": []bool{true}}, "step_outputs": map[string]any{"type": "object", "additionalProperties": str()}}, "pending_id", "run_id", "pending_status", "run_status", "restricted", "routine_revision_pinned", "step_outputs")
	for _, path := range []string{"/api/v1/pages/{slug}/panels/{panelId}/actions/{actionId}", "/api/v1/pages/{slug}/application/actions/{panelId}/{actionId}"} {
		previous := pagesSchemaCatalog()["POST "+path]
		if previous.Response == nil {
			previous = pageProjectSchemaCatalog()["POST "+path]
		}
		variants := []any{ref("RestrictedPageWorkflowReceipt")}
		if previous.Response != nil {
			variants = append(variants, previous.Response)
		}
		components["RestrictedPageWorkflowRequest"] = obj(map[string]any{"inputs": map[string]any{"type": "object", "additionalProperties": true}, "publication": map[string]any{"type": "integer", "minimum": 1}, "expected_intent_hash": str()}, "inputs", "expected_intent_hash")
		requests := []any{ref("RestrictedPageWorkflowRequest")}
		if previous.Request != nil {
			requests = append(requests, previous.Request)
		}
		previous.Request = map[string]any{"anyOf": requests}
		previous.Response = map[string]any{"anyOf": variants}
		previous.SuccessStatuses = []string{"202"}
		routes["POST "+path] = previous
	}
	statusPath := "GET /api/v1/pages/{slug}/application/actions/{pendingId}"
	previous := pageProjectSchemaCatalog()[statusPath]
	routes[statusPath] = DomainSchema{Response: map[string]any{"anyOf": []any{previous.Response, ref("RestrictedPageWorkflowStatus")}}, SuccessStatuses: []string{"200"}}
	return routes, components
}
