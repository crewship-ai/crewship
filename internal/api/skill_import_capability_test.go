package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSkillImportRouteHonorsLiveCapability(t *testing.T) {
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "import-crew", ws, "Engineering", "engineering")
	agent := seedAgentRow(t, db, "import-agent", ws, crew, "Alex", "alex", "AGENT")
	token := seedRoleMemberToken(t, db, ws, "skill-viewer", "VIEWER", "skillimportcapability000000000")
	if _, err := db.Exec(`UPDATE workspace_members SET access_mode='trusted',capabilities='["chat","skill.create"]' WHERE user_id='skill-viewer'`); err != nil {
		t.Fatal(err)
	}
	router, err := NewRouter(db, "skill-import-regression-secret-long-enough", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	request := func(content string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]string{"content": content})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+ws+"/skills/import", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	response := request(validSkillMDForAPI)
	if response.Code != http.StatusCreated {
		t.Fatalf("granted VIEWER import = %d, want201: %s", response.Code, response.Body.String())
	}
	// Import adds a library entry. Assignment and execution are separate actions.
	var skillID, version, verification string
	if err := db.QueryRowContext(t.Context(), `SELECT id, version, verification FROM skills WHERE workspace_id=? AND slug='api-test-skill'`, ws).Scan(&skillID, &version, &verification); err != nil {
		t.Fatal(err)
	}
	if version != "1.0.0" || verification != "UNVERIFIED" {
		t.Fatalf("direct import version=%q verification=%q", version, verification)
	}
	var assignments, invocations, work int
	if err := db.QueryRowContext(t.Context(), `SELECT
		(SELECT count(*) FROM agent_skills WHERE skill_id=?),
		(SELECT count(*) FROM skill_invocations WHERE skill_id=?),
		(SELECT count(*) FROM work_items WHERE agent_id=?)`, skillID, skillID, agent).Scan(&assignments, &invocations, &work); err != nil {
		t.Fatal(err)
	}
	if assignments != 0 || invocations != 0 || work != 0 {
		t.Fatalf("import created assignments=%d invocations=%d work items=%d", assignments, invocations, work)
	}
	if _, err := db.Exec(`UPDATE workspace_members SET capabilities='["chat"]' WHERE user_id='skill-viewer'`); err != nil {
		t.Fatal(err)
	}
	InvalidateCapabilityCache(ws, "skill-viewer")
	response = request(strings.ReplaceAll(validSkillMDForAPI, "api-test-skill", "revoked-skill"))
	if response.Code != http.StatusForbidden {
		t.Fatalf("revoked VIEWER import = %d, want403: %s", response.Code, response.Body.String())
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM skills WHERE slug='revoked-skill'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("denied import created a skill")
	}
}

// Approval imports a staged proposal. It is not a per-version gate on direct imports.
func TestSkillProposalApprovalAndAssignmentDoNotStartWork(t *testing.T) {
	setTestEncryptionKey(t)
	chat, submitter, owner, ws, agent := newChatStartFixture(t, nil)
	db := chat.db
	root, file := stagedSkillFixture(t, "crew-st", "crew-st", "proposal-demo")
	router, err := NewRouter(db, "skill-proposal-regression-secret-long-enough", newTestLogger(), WithOutputBasePath(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	viewer := seedRoleMemberToken(t, db, ws, "skill-viewer", "VIEWER", "skillproposalviewer0000000000")
	execOrFatal(t, db, `UPDATE workspace_members SET access_mode='trusted', capabilities='["chat","skill.create"]' WHERE user_id='skill-viewer'`)
	ownerToken := mintTokenFor(t, db, owner, "skillproposalowner00000000000")
	post := func(token, path string, body any, want int) {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path+"?workspace_id="+ws, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Fatalf("%s = %d, want %d: %s", path, rr.Code, want, rr.Body.String())
		}
	}
	const approve = "/api/v1/skills/proposed/approve"
	proposal := approveBody{CrewID: "crew-st", FileName: file}
	post(viewer, approve, proposal, http.StatusForbidden)
	post(ownerToken, approve, proposal, http.StatusOK)
	var id string
	if err := db.QueryRowContext(t.Context(), `SELECT id FROM skills WHERE workspace_id=? AND slug='proposal-demo'`, ws).Scan(&id); err != nil {
		t.Fatal(err)
	}
	check := func(assigned bool) {
		t.Helper()
		block, err := covCfgHandler(db).resolveSkillsBlock(httptest.NewRequest("GET", "/", nil), nil, agent)
		if err != nil || strings.Contains(block, "Staged skill body for tests") != assigned {
			t.Fatalf("expected proposal in agent prompt = %v, error = %v", assigned, err)
		}
		var work, uses int
		if err := db.QueryRowContext(t.Context(), `SELECT
			(SELECT count(*) FROM work_items WHERE agent_id=?),
			(SELECT count(*) FROM skill_invocations WHERE skill_id=?)`, agent, id).Scan(&work, &uses); err != nil {
			t.Fatal(err)
		}
		if work != 0 || uses != 0 || submitter.calls.Load() != 0 {
			t.Fatalf("unexpected work=%d uses=%d submissions=%d", work, uses, submitter.calls.Load())
		}
	}
	check(false)
	assign := "/api/v1/agents/" + agent + "/skills"
	binding := map[string]string{"skill_id": id}
	post(viewer, assign, binding, http.StatusForbidden)
	check(false)
	post(ownerToken, assign, binding, http.StatusCreated)
	check(true)

	// A separate human send reaches the fake chat bridge, without a model or container.
	rr, _ := doChatStart(t, chat, ws, chatStartReq{agentID: agent, userID: owner, role: "OWNER", key: "proposal-chat", content: "Use the demo skill", send: true})
	if rr.Code != http.StatusCreated || submitter.calls.Load() != 1 {
		t.Fatalf("explicit send = %d, submissions = %d", rr.Code, submitter.calls.Load())
	}
}
