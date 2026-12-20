package api

import (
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
