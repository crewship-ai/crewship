package main

import "testing"

func TestRemainingCrewAgentCatalogUsesConcreteContracts(t *testing.T) {
	routes, components := remainingCrewAgentSchemaCatalogV1()
	if len(routes) < 45 {
		t.Fatalf("remaining crew/agent catalog has %d routes, want at least 45", len(routes))
	}
	for route, contract := range routes {
		// A 204 contract has no body by definition, so "concrete response
		// schema" does not apply to it — declaring one would describe bytes the
		// handler never writes.
		if len(contract.SuccessStatuses) == 1 && contract.SuccessStatuses[0] == "204" {
			if contract.Response != nil {
				t.Fatalf("%s is declared 204 but also carries a response schema", route)
			}
			continue
		}
		if contract.Response == nil {
			t.Fatalf("%s has no response schema", route)
		}
		name := contract.Response["$ref"].(string)[len("#/components/schemas/"):]
		schema, ok := components[name].(map[string]any)
		if !ok {
			// Two routes point at components owned by other catalogs, on
			// purpose: the shapes there are graded against the handler structs.
			if name == "HireResponse" || name == "AgentCredentialList" {
				continue
			}
			t.Fatalf("%s references missing component %q", route, name)
		}
		if schema["type"] == "object" && len(schema) == 1 {
			t.Fatalf("%s component %q is generic", route, name)
		}
	}
}

func TestRemainingCrewAgentCatalogIsWired(t *testing.T) {
	doc := buildDocument([]route{
		{method: "GET", path: "/api/v1/agents/{agentId}/learning"},
		{method: "POST", path: "/api/v1/agents/hire"},
		{method: "PUT", path: "/api/v1/crews/{crewId}/policy"},
	})
	paths := doc["paths"].(map[string]any)
	for path, method := range map[string]string{
		"/api/v1/agents/{agentId}/learning": "get",
		"/api/v1/agents/hire":               "post",
		"/api/v1/crews/{crewId}/policy":     "put",
	} {
		op := paths[path].(map[string]any)[method].(map[string]any)
		response := op["responses"].(map[string]any)["200"].(map[string]any)
		schema := response["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
		if schema["$ref"] == nil {
			t.Errorf("%s %s response is not a component reference: %#v", method, path, schema)
		}
	}
	request := paths["/api/v1/agents/hire"].(map[string]any)["post"].(map[string]any)["requestBody"].(map[string]any)
	requestSchema := request["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	if requestSchema["$ref"] == nil {
		t.Fatalf("hire request is not a concrete component reference: %#v", requestSchema)
	}
}

func TestRoutineTagReceiptSchema(t *testing.T) {
	const path = "/api/v1/workspaces/{workspaceId}/pipelines/{slug}/tags"
	doc := buildDocument([]route{{method: "PUT", path: path}})
	op := doc["paths"].(map[string]any)[path].(map[string]any)["put"].(map[string]any)
	response := op["responses"].(map[string]any)["200"].(map[string]any)
	schema := response["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	if schema["$ref"] != "#/components/schemas/RoutineTagReceiptV1" {
		t.Fatalf("put routine tags response schema = %v", schema)
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	receipt := schemas["RoutineTagReceiptV1"].(map[string]any)
	props := receipt["properties"].(map[string]any)
	if props["created"].(map[string]any)["type"] != "boolean" || props["tags"].(map[string]any)["nullable"] != true {
		t.Fatalf("invalid routine tag receipt properties: %v", props)
	}
}
