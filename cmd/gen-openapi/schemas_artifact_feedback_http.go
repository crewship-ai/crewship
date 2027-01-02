package main

func artifactProjectFeedbackSchemaCatalog() map[string]DomainSchema {
	routes := map[string]DomainSchema{}
	add := func(method, suffix, response, request, status string) {
		definition := DomainSchema{Response: ref(response), SuccessStatuses: []string{status}, ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "500", "503"}}
		if request == "" {
			definition.NoRequest = true
		} else {
			definition.Request, definition.RequestRequired = ref(request), true
		}
		routes[method+" /api/v1/pages/{slug}/artifact"+suffix] = definition
	}
	add("GET", "/comments", "ArtifactProjectSnapshot", "", "200")
	add("POST", "/restore", "ArtifactProjectMutationResponse", "ArtifactProjectVersionRequest", "200")
	add("POST", "/share", "ArtifactProjectShareResponse", "ArtifactProjectShareRequest", "200")
	share := routes["POST /api/v1/pages/{slug}/artifact/share"]
	share.Response = map[string]any{"oneOf": []any{ref("ArtifactProjectShareResponse"), ref("ArtifactShareOpening")}, "description": "With dry_run: who can open the artifact once it is shared. Otherwise the shared version."}
	routes["POST /api/v1/pages/{slug}/artifact/share"] = share
	add("GET", "/address", "ArtifactAddress", "", "200")
	add("PUT", "/address", "ArtifactAddress", "ArtifactAddressRequest", "200")
	put := routes["PUT /api/v1/pages/{slug}/artifact/address"]
	put.ErrorStatuses = []string{"400", "401", "403", "404", "409", "413", "429", "500", "503"}
	routes["PUT /api/v1/pages/{slug}/artifact/address"] = put
	add("DELETE", "/address", "ArtifactAddress", "", "200")
	routes["GET /api/v1/artifact-addresses/{name}"] = DomainSchema{NoRequest: true, Response: ref("ArtifactAddressTarget"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"401", "404", "500"}}
	add("GET", "/content-access", "ArtifactContentAccess", "", "200")
	add("PUT", "/content-access", "ArtifactContentAccess", "ArtifactContentAccessRequest", "200")
	add("DELETE", "/content-access", "ArtifactContentAccess", "", "200")
	remove := routes["DELETE /api/v1/pages/{slug}/artifact/content-access"]
	remove.Parameters = []map[string]any{{"name": "agent_id", "in": "query", "required": true, "schema": map[string]any{"type": "string"}, "description": "The agent whose permission ends."}}
	routes["DELETE /api/v1/pages/{slug}/artifact/content-access"] = remove
	const card = "/api/v1/agents/{agentId}/chats/{chatId}/content-requests/{requestId}"
	routes["GET "+card] = DomainSchema{NoRequest: true, Response: ref("ArtifactContentRequest"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"401", "403", "404", "500"}}
	routes["POST "+card] = DomainSchema{Request: ref("ArtifactContentRequestAnswer"), RequestRequired: true, Response: ref("ArtifactContentRequest"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "500"}}
	add("POST", "/comments", "ArtifactProjectComment", "ArtifactProjectCommentRequest", "201")
	add("POST", "/comments/{commentId}/reply", "ArtifactProjectReply", "ArtifactProjectReplyRequest", "200")
	return routes
}
