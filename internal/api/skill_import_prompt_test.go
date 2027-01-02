package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/skills"
)

func TestDirectSkillImportNeedsAssignmentForPrompt(t *testing.T) {
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "prompt-crew", ws, "Engineering", "engineering")
	agent := seedAgentRow(t, db, "prompt-agent", ws, crew, "Scout", "scout", "AGENT")
	viewer := seedRoleMemberToken(t, db, ws, "prompt-viewer", "VIEWER", "promptviewer0000000000000000")
	execOrFatal(t, db, `UPDATE workspace_members SET access_mode='trusted', capabilities='["chat","skill.create"]'
		WHERE workspace_id=? AND user_id='prompt-viewer'`, ws)
	router, err := NewRouter(db, "synthetic-skill-prompt-test-secret", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)

	const marker = "Summarize the synthetic weather bulletin."
	body, err := json.Marshal(map[string]string{"content": validSkillMDForAPI + "\n" + marker})
	if err != nil {
		t.Fatal(err)
	}
	rr := e2eFixturePost(router, "/api/v1/workspaces/"+ws+"/skills/import", viewer, string(body))
	if rr.Code != http.StatusCreated {
		t.Fatalf("import status = %d, want 201", rr.Code)
	}
	var imported skills.ImportResult
	if err := json.Unmarshal(rr.Body.Bytes(), &imported); err != nil || !imported.Created || imported.SkillID == "" {
		t.Fatalf("expected a newly imported skill with an ID, decode error = %v", err)
	}

	config := covCfgHandler(db)
	check := func(wantBindings int) {
		t.Helper()
		var bindings, uses, tasks, work, runs int
		err := db.QueryRowContext(t.Context(), `SELECT
			(SELECT count(*) FROM agent_skills WHERE skill_id=?),
			(SELECT count(*) FROM skill_invocations WHERE skill_id=?),
			(SELECT count(*) FROM assignments WHERE assigned_to_id=?),
			(SELECT count(*) FROM work_items WHERE agent_id=?),
			(SELECT count(*) FROM journal_entries WHERE workspace_id=? AND entry_type IN ('run.started', 'pipeline.run.started'))`,
			imported.SkillID, imported.SkillID, agent, agent, ws).Scan(&bindings, &uses, &tasks, &work, &runs)
		if err != nil {
			t.Fatal(err)
		}
		if bindings != wantBindings || uses != 0 || tasks != 0 || work != 0 || runs != 0 {
			t.Fatalf("bindings=%d (want %d), invocations=%d tasks=%d work=%d runs=%d", bindings, wantBindings, uses, tasks, work, runs)
		}
		block, err := config.resolveSkillsBlock(httptest.NewRequest(http.MethodGet, "/", nil), nil, agent)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(block, marker); got != wantBindings {
			t.Fatalf("imported instruction appears %d times in agent prompt, want %d", got, wantBindings)
		}
	}
	check(0)

	token := mintTokenFor(t, db, owner, "promptowner00000000000000000")
	binding, err := json.Marshal(map[string]string{"skill_id": imported.SkillID})
	if err != nil {
		t.Fatal(err)
	}
	rr = e2eFixturePost(router, "/api/v1/agents/"+agent+"/skills?workspace_id="+ws, token, string(binding))
	if rr.Code != http.StatusCreated {
		t.Fatalf("assignment status = %d, want 201", rr.Code)
	}
	check(1)
}
