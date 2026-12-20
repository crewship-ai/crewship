package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

func TestCodexReadinessEvidence(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	inv := &devcontainer.ToolchainInventory{SchemaVersion: 1, ImageID: id, Status: "recorded", Tools: []devcontainer.ToolchainTool{{Binary: "codex", Path: "/bin/codex", Version: "0.177.4", Status: "observed"}}}
	build := launchCheck{}
	live := orchestrator.CodexRuntimeEvidence{}
	check := func(outer, pilot bool, uid int, want string) {
		t.Helper()
		r := assessCodex(build, live, "cache", outer, pilot, false, uid)
		if r.State != want {
			t.Fatalf("want %s, got %+v", want, r)
		}
	}
	check(false, false, 1001, "unknown")
	build.inventory = inv
	check(false, false, 1002, "installed")
	inv.Qualification = &devcontainer.ToolchainQualification{ImageID: id, Status: "passed", Tools: []devcontainer.ToolchainProbe{{Binary: "codex", Status: "passed"}}}
	check(false, false, 1001, "offline_startup")
	live.Inspected = true
	live.Shell = managedlaunch.ShellVerified
	check(false, false, 1001, "shell_verified")
	check(true, false, 500, "offline_startup")
	build.descriptor = &managedlaunch.Descriptor{}
	check(true, false, 500, "shell_verified")
	check(true, false, 1002, "blocked")
	check(false, true, 1001, "blocked")
	live.ImageMismatch = true
	check(false, false, 500, "offline_startup")
	check(true, false, 500, "blocked")
	live = orchestrator.CodexRuntimeEvidence{AttestationFailed: true}
	check(true, false, 500, "blocked")
	live = orchestrator.CodexRuntimeEvidence{Shell: managedlaunch.Blocked}
	check(false, false, 500, "blocked")
	live = orchestrator.CodexRuntimeEvidence{}
	inv.Qualification.Tools[0].Status = "version_mismatch"
	check(false, false, 500, "blocked")
}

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
	patch("other", `{"cli_adapter":"CODEX_CLI","tool_profile":"FULL"}`, 409)
	patch("other", `{"cli_adapter":"CODEX_CLI","tool_profile":"MINIMAL"}`, 200)
	patch("other", `{"tool_profile":"CODING"}`, 409)
	patch("existing", `{"cli_adapter":"CLAUDE_CODE"}`, 200)
	r := rig.h.codex.read(t.Context(), rig.wsID, rig.crewID)
	for _, want := range []string{"pin", "lock", "inventory", "legacy"} {
		if !strings.Contains(r.Summary(), want) {
			t.Fatalf("missing %s: %s", want, r.Summary())
		}
	}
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

type consentFlip struct {
	codexInspector
	rig *covACRig
}

func (c consentFlip) ManagedPilot(string) bool { return false }
func (c consentFlip) InspectCodexRuntime(ctx context.Context, _, crew, _, _, _, _ string, _ bool, _ *managedlaunch.Descriptor) orchestrator.CodexRuntimeEvidence {
	if _, err := c.rig.db.ExecContext(ctx, "UPDATE crews SET allow_codex_outer_sandbox=1 WHERE id=?", crew); err != nil {
		panic(err)
	}
	return orchestrator.CodexRuntimeEvidence{}
}
func TestCodexReadinessRechecksConsentInWriter(t *testing.T) {
	rig := newCovACRig(t)
	createAgentWith(t, rig, "edit", "CLAUDE_CODE")
	rig.h.codex.runtime = consentFlip{rig: rig}
	var id, adapter string
	if err := rig.db.QueryRow("SELECT id FROM agents WHERE slug='edit'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("PATCH", "/api/v1/agents/"+id, strings.NewReader(`{"cli_adapter":"CODEX_CLI"}`))
	req.SetPathValue("agentId", id)
	rec := httptest.NewRecorder()
	rig.h.Update(rec, withWorkspaceUser(req, rig.userID, rig.wsID, "OWNER"))
	if err := rig.db.QueryRow("SELECT cli_adapter FROM agents WHERE id=?", id).Scan(&adapter); err != nil || adapter != "CLAUDE_CODE" || rec.Code != 409 || !strings.Contains(rec.Body.String(), "isolation changed") {
		t.Fatalf("%v %s %d %s", err, adapter, rec.Code, rec.Body.String())
	}
}
