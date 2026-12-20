package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCodexReadinessActivationAndRepair(t *testing.T) {
	rig := newCovACRig(t)
	t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "")
	setCrewImage(t, rig, "old", "{}")
	createAgentWith(t, rig, "existing", "CODEX_CLI")
	t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "danger-full-access")
	createAgentWith(t, rig, "other", "CLAUDE_CODE")
	rec := httptest.NewRecorder()
	rig.h.Create(rec, rig.req(t, "OWNER", `{"crew_id":"`+rig.crewID+`","name":"new","slug":"new","agent_role":"AGENT","cli_adapter":"CODEX_CLI","tool_profile":"CODING"}`))
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "codex_shell_blocked") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	patch := func(slug, body string, want int) {
		t.Helper()
		var id string
		if err := rig.db.QueryRow("SELECT id FROM agents WHERE slug=?", slug).Scan(&id); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("PATCH", "/api/v1/agents/"+id, strings.NewReader(body))
		req.SetPathValue("agentId", id)
		rec := httptest.NewRecorder()
		rig.h.Update(rec, withWorkspaceUser(req, rig.userID, rig.wsID, "OWNER"))
		if rec.Code != want {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
	patch("existing", `{"cli_adapter":"CODEX_CLI","description":"repair"}`, 200)
	patch("existing", `{"tool_profile":"FULL"}`, 409)
	patch("other", `{"cli_adapter":"CODEX_CLI","tool_profile":"FULL"}`, 409)
	patch("other", `{"cli_adapter":"CODEX_CLI","tool_profile":"MINIMAL"}`, 200)
	patch("other", `{"tool_profile":"CODING"}`, 409)
	patch("existing", `{"cli_adapter":"CLAUDE_CODE"}`, 200)
}

func TestCodexReadinessCreationPaths(t *testing.T) {
	t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "danger-full-access")
	t.Run("template override", func(t *testing.T) {
		db := setupTestDB(t)
		user := seedTestUser(t, db)
		ws := seedTestWorkspace(t, db, user)
		if _, err := db.Exec(`INSERT INTO crew_templates (id,name,slug,category,agents_json,is_builtin,workspace_id) VALUES ('execution','Execution','execution','CUSTOM',?,0,?)`, ctpAgentsJSON(t, "ANTHROPIC", "solo"), ws); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/api/v1/crew-templates/execution/deploy", strings.NewReader(`{"crew_name":"Selected","crew_slug":"selected","llm_provider":"OPENAI","cli_adapter":"CODEX_CLI","llm_model":"gpt-5.5"}`))
		req.SetPathValue("slug", "execution")
		rec := httptest.NewRecorder()
		NewCrewTemplateHandler(db, newTestLogger()).Deploy(rec, withWorkspaceUser(req, user, ws, "OWNER"))
		var count int
		if err := db.QueryRow("SELECT count(*) FROM crews WHERE slug='selected'").Scan(&count); err != nil || count != 0 || rec.Code != 409 {
			t.Fatalf("%v %d %d %s", err, count, rec.Code, rec.Body.String())
		}
	})
	t.Run("onboarding rechecks at apply", func(t *testing.T) {
		t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "")
		h, user, ws := opFixture(t)
		rec, proposal := opCreateRaw(t, h, user, ws, map[string]any{"crew_name": "Bespoke Crew", "llm_provider": "OPENAI", "agents": []map[string]string{{"name": "Solo Agent", "role": "Does the job"}}})
		if rec.Code != 201 {
			t.Fatal(rec.Body.String())
		}
		t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "danger-full-access")
		if rr := opApply(h, user, ws, proposal.ID, "OWNER", nil); rr.Code != 409 {
			t.Fatalf("%d %s", rr.Code, rr.Body.String())
		}
		t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "")
		if rr := opApply(h, user, ws, proposal.ID, "OWNER", nil); rr.Code != 201 {
			t.Fatalf("%d %s", rr.Code, rr.Body.String())
		}
	})
	t.Run("internal", func(t *testing.T) {
		h, ws, _ := newInternalStatusCovHandler(t)
		crew := seedCrewRow(t, h.db, "crew-cov-1", ws, "Crew Cov", "crew-cov")
		req := httptest.NewRequest("POST", "/api/v1/internal/agents?workspace_id="+ws, strings.NewReader(`{"name":"Agent","cli_adapter":"CODEX_CLI","crew_id":"`+crew+`"}`))
		rec := httptest.NewRecorder()
		h.CreateAgent(rec, req)
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), "codex_shell_blocked") {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	})
}

func TestCodexReadinessSetupBeforeWrites(t *testing.T) {
	t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "danger-full-access")
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	roster := strings.ReplaceAll(ctpAgentsJSON(t, "OPENAI", "solo"), "CLAUDE_CODE", "CODEX_CLI")
	if _, err := db.Exec(`INSERT INTO crew_templates(id,name,slug,category,agents_json,is_builtin,workspace_id) VALUES('custom','Custom','custom','CUSTOM',?,0,?)`, roster, ws); err != nil {
		t.Fatal(err)
	}
	h := NewOnboardingHandler(db, nil, newTestLogger())
	for _, selection := range []string{`"cli_adapter":"CODEX_CLI","agent_name":"Solo"`, `"crew_template_slug":"custom"`} {
		req := httptest.NewRequest("POST", "/api/v1/onboarding/setup", strings.NewReader(`{"crew_name":"New","llm_provider":"OPENAI","credential_value":"fixture",`+selection+`}`))
		rec := httptest.NewRecorder()
		h.Setup(rec, withWorkspaceUser(req, user, ws, "OWNER"))
		var writes int
		if err := db.QueryRow("SELECT onboarding_completed + (SELECT count(*) FROM credentials WHERE workspace_id=?) + (SELECT count(*) FROM crews WHERE workspace_id=?) FROM users WHERE id=?", ws, ws, user).Scan(&writes); err != nil || writes != 0 || rec.Code != 409 || !strings.Contains(rec.Body.String(), "override") {
			t.Fatalf("%v writes=%d %d %s", err, writes, rec.Code, rec.Body.String())
		}
	}
}

func TestCodexReadinessNewCrew(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	h := NewCrewHandler(db, newTestLogger())
	for mode, want := range map[string]string{"danger-full-access": "blocked", "": "unknown"} {
		t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", mode)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/v1/crews?codex_readiness=new", nil)
		h.List(rec, withWorkspaceUser(req, user, ws, "OWNER"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"`+want+`"`) {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestCrewReadinessResponseContract(t *testing.T) {
	rig := newCovACRig(t)
	h := NewCrewHandler(rig.db, newTestLogger())
	schemas := compileResponseSchemas(t, "CrewListResponse", "CrewRead")
	for _, tc := range []struct {
		query, schema string
		detail        bool
	}{
		{"", "CrewListResponse", false}, {"?codex_readiness=new", "CrewListResponse", false},
		{"", "CrewRead", true}, {"?codex_readiness=1", "CrewRead", true},
	} {
		for _, mode := range []string{"", "danger-full-access"} {
			t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", mode)
			path, handler := "/api/v1/crews", h.List
			if tc.detail {
				path += "/" + rig.crewID
				handler = h.Get
			}
			req := httptest.NewRequest("GET", path+tc.query, nil)
			if tc.detail {
				req.SetPathValue("crewId", rig.crewID)
			}
			rec := httptest.NewRecorder()
			handler(rec, withWorkspaceUser(req, rig.userID, rig.wsID, "OWNER"))
			var body any
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
				t.Fatal(rec.Code, rec.Body.String())
			}
			schema := schemas[tc.schema]
			if err := schema.Validate(body); err != nil {
				t.Fatalf("%s: %v", req.URL, err)
			}
			if tc.query == "" {
				if !tc.detail {
					if rows, ok := body.([]any); !ok || len(rows) == 0 {
						t.Fatal("expected a nonempty crew array")
					}
				}
				if strings.Contains(rec.Body.String(), "codex_readiness") {
					t.Fatal("unexpected readiness on default read")
				}
				continue
			}
			report := body.(map[string]any)["codex_readiness"].(map[string]any)
			delete(report, "state")
			if schema.Validate(body) == nil {
				t.Fatal("accepted readiness without state", req.URL)
			}
		}
	}
}
