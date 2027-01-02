package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestMissionTemplateBrowse(t *testing.T) {
	s := pageStub(t)
	const item = `{"id":"workflow-7","name":"Release","is_builtin":true,"template_json":{"steps":[{"title":"Check build"}]}}`
	for _, path := range []string{"/api/v1/templates", "/api/v1/templates/workflow-7"} {
		s.OnGet(path, func(r *http.Request, _ []byte) (int, []byte, string) {
			if r.URL.Query().Get("workspace_id") != covWSCli3 {
				t.Error("wrong template workspace")
			}
			if path == "/api/v1/templates" {
				return 200, []byte("[" + item + "]"), "application/json"
			}
			return 200, []byte(item), "application/json"
		})
	}
	out, err := runPageCLI(t, "", "mission", "template", "list", "--format", "quiet")
	if err != nil || strings.TrimSpace(out) != "workflow-7" {
		t.Fatalf("quiet list: %q, %v", out, err)
	}
	out, err = runPageCLI(t, "", "mission", "template", "get", "workflow-7", "--format", "json")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, "Check build") {
		t.Fatalf("definition: %q, %v", out, err)
	}
}

func TestMissionCreateWithTemplate(t *testing.T) {
	s := pageStub(t)
	covMissionStubs(s)
	const path = "/api/v1/crews/" + covMissionCrew + "/missions"
	s.OnGet("/api/v1/templates/workflow-7", clitest.JSONResponse(200, map[string]string{"id": "workflow-7"}))
	s.OnPost(path, clitest.JSONResponse(201, map[string]string{"id": covMissionIDCli7, "title": "Deploy"}))
	if _, err := runPageCLI(t, "", "mission", "create", "--crew", "alpha", "--title", "Deploy", "--template", "workflow-7"); err != nil {
		t.Fatal(err)
	}
	posts := s.CallsFor("POST", path)
	var body map[string]any
	if len(posts) != 1 || json.Unmarshal(posts[0].Body, &body) != nil || body["workflow_template"] != "workflow-7" || body["lead_agent_id"] != covLeadID {
		t.Fatalf("mission request: %v", body)
	}
	s.OnGet(path+"/"+covMissionIDCli7, clitest.JSONResponse(200, map[string]string{"id": covMissionIDCli7, "workflow_template": "workflow-7"}))
	out, err := runPageCLI(t, "", "mission", "get", covMissionIDCli7, "--format", "json")
	if err != nil || !strings.Contains(out, "workflow-7") {
		t.Fatalf("saved template: %q, %v", out, err)
	}
}

func TestMissionCreateUnavailableTemplate(t *testing.T) {
	s := pageStub(t)
	s.OnGet("/api/v1/templates/other", clitest.JSONResponse(404, map[string]string{"error": "missing"}))
	if _, err := runPageCLI(t, "", "mission", "create", "--crew", "alpha", "--title", "Deploy", "--template", "other"); err == nil || len(s.CallsFor("GET", "/api/v1/templates/other")) != 1 {
		t.Fatal("expected a failed template lookup before mission creation")
	}
}
