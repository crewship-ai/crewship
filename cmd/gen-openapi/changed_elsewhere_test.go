package main

import (
	"strings"
	"testing"
)

func TestChangedElsewhereIsDocumented(t *testing.T) {
	spec := loadSpecOperations(t)
	for _, c := range []struct{ path, method, field string }{
		{"/api/v1/workspaces/{workspaceId}/pipelines/save", "post", "definition_hash"},
		{"/api/v1/credentials/{credentialId}", "patch", "crew_ids"},
		{"/api/v1/credentials/{credentialId}", "put", "crew_ids"},
		{"/api/v1/integrations/composio/agents/{agentId}/bind", "post", "tools_hash"},
	} {
		responses := spec[c.path][c.method].Responses
		conflict := string(responses["409"])
		if !strings.Contains(conflict, "changed_elsewhere") || !strings.Contains(conflict, c.field) {
			t.Errorf("%s %s: 409 = %s", c.method, c.path, conflict)
		}
		if len(responses["404"]) == 0 {
			t.Errorf("%s %s: 404 is undocumented", c.method, c.path)
		}
	}
	save := spec["/api/v1/workspaces/{workspaceId}/pipelines/save"]["post"].Responses
	if len(save["201"]) == 0 || len(save["200"]) != 0 {
		t.Error("a routine save answers 201, not 200")
	}
}
