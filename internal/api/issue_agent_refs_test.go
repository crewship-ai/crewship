package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatentities"
)

// An agent knows its teammates, its crew and its projects by slug only. These
// pin that the issue tools take the slug, and that a slug reaches no further
// than a delegation would.

func storedAssignee(t *testing.T, h *InternalIssueHandler, identifier string) (kind, id, delegate string) {
	t.Helper()
	if err := h.db.QueryRow(`SELECT COALESCE(assignee_type,''), COALESCE(assignee_id,''), COALESCE(delegate_agent_id,'') FROM missions WHERE identifier = ?`, identifier).Scan(&kind, &id, &delegate); err != nil {
		t.Fatal(err)
	}
	return
}

func agentSlug(t *testing.T, h *InternalIssueHandler, id string) (slug string) {
	t.Helper()
	if err := h.db.QueryRow(`SELECT slug FROM agents WHERE id = ?`, id).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	if slug == id {
		t.Fatalf("fixture agent %q has its id as slug; the test would prove nothing", id)
	}
	return
}

func TestInternalIssueCreate_AssigneeAndProjectBySlug(t *testing.T) {
	f := newChatIssueFixture(t)
	slug := agentSlug(t, f.h, "agent-worker")
	execOrFatal(t, f.h.db, `INSERT INTO projects (id, workspace_id, name, slug) VALUES ('prj-1', ?, 'Spring launch', 'spring-launch')`, f.workspace)

	body := f.createBody("by-slug", "Write the letter")
	body["assignee_type"], body["assignee_id"], body["project_id"] = "agent", slug, "spring-launch"
	created := chatIssueJSON(t, chatIssueCall(t, f.h.Create, "POST", "", body), 201)
	identifier, _ := created["identifier"].(string)
	if kind, id, delegate := storedAssignee(t, f.h, identifier); kind != "agent" || id != "agent-worker" || delegate != "agent-worker" {
		t.Errorf("assignee = %q %q delegate %q, want the agent's id", kind, id, delegate)
	}
	var project string
	if err := f.h.db.QueryRow(`SELECT COALESCE(project_id,'') FROM missions WHERE identifier = ?`, identifier).Scan(&project); err != nil || project != "prj-1" {
		t.Errorf("project = %q err %v, want prj-1", project, err)
	}
	// The same key and words is a retry, not a second issue.
	if again := chatIssueJSON(t, chatIssueCall(t, f.h.Create, "POST", "", body), 200); again["id"] != created["id"] {
		t.Errorf("retry made %v, want %v", again["id"], created["id"])
	}
}

func TestInternalIssueUpdateAndList_AssigneeBySlug(t *testing.T) {
	h, wsID, crewID, leadID, _ := newInternalIssueHandler(t)
	slug := agentSlug(t, h, "agent-worker")
	seedIssue(t, h.db, wsID, crewID, leadID, "ENG-1", "BACKLOG")
	for name, kind := range map[string]string{"type omitted": "", "type agent": `,"assignee_type":"agent"`} {
		t.Run(name, func(t *testing.T) {
			execOrFatal(t, h.db, `UPDATE missions SET assignee_id = NULL, assignee_type = NULL, delegate_agent_id = NULL WHERE identifier = 'ENG-1'`)
			rr := httptest.NewRecorder()
			h.UpdateStatus(rr, internalPatch("ENG-1", `{"workspace_id":"`+wsID+`","agent_id":"`+leadID+`","assignee_id":"`+slug+`"`+kind+`}`, crewBoundCtx1186(wsID, crewID)))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rr.Code, rr.Body)
			}
			if kind, id, delegate := storedAssignee(t, h, "ENG-1"); kind != "agent" || id != "agent-worker" || delegate != "agent-worker" {
				t.Errorf("assignee = %q %q delegate %q, want the agent's id", kind, id, delegate)
			}
		})
	}
	for filter, want := range map[string]int{slug: 1, "agent-worker": 1, "nobody": 0} {
		rr := httptest.NewRecorder()
		h.List(rr, internalList("?workspace_id="+wsID+"&assignee_id="+filter, crewBoundCtx1186(wsID, crewID)))
		var rows []map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &rows); err != nil || len(rows) != want {
			t.Errorf("filter %q = %d rows err %v, want %d", filter, len(rows), err, want)
		}
	}
}

// A slug opens no crew that a delegation could not reach.
func TestSecInternalIssue_AssigneeSlugNeedsCrewConnection(t *testing.T) {
	h, wsID, crewA, leadID, _ := newInternalIssueHandler(t)
	crewB, leadB, _ := seedSiblingCrewBIssue(t, h.db, wsID, "BACKLOG")
	seedIssue(t, h.db, wsID, crewA, leadID, "ENG-1", "BACKLOG")
	try := func(slug string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		h.UpdateStatus(rr, internalPatch("ENG-1", `{"workspace_id":"`+wsID+`","agent_id":"`+leadID+`","assignee_id":"`+slug+`"}`, crewBoundCtx1186(wsID, crewA)))
		return rr
	}
	for _, slug := range []string{"leadbmut", "nobody"} {
		rr := try(slug)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "slug") {
			t.Errorf("%s: status = %d body=%s, want 400 that asks for a slug", slug, rr.Code, rr.Body)
		}
		if _, id, _ := storedAssignee(t, h, "ENG-1"); id != "" {
			t.Fatalf("%s: assignee stored as %q", slug, id)
		}
	}
	execOrFatal(t, h.db, `INSERT INTO crew_connections (id, workspace_id, from_crew_id, to_crew_id, direction, status, created_at) VALUES ('cc-1', ?, ?, ?, 'unidirectional', 'active', datetime('now'))`, wsID, crewA, crewB)
	if rr := try("leadbmut"); rr.Code != http.StatusOK {
		t.Fatalf("connected crew: status = %d body=%s", rr.Code, rr.Body)
	}
	if _, id, _ := storedAssignee(t, h, "ENG-1"); id != leadB {
		t.Errorf("assignee = %q, want %q", id, leadB)
	}
	execOrFatal(t, h.db, `UPDATE agents SET deleted_at = datetime('now') WHERE id = ?`, leadB)
	if rr := try("leadbmut"); rr.Code != http.StatusBadRequest {
		t.Errorf("deleted agent: status = %d body=%s, want 400", rr.Code, rr.Body)
	}
}

func TestInternalProposalCreate_NamesBySlug(t *testing.T) {
	f, r, _ := proposalFixture(t)
	slug := agentSlug(t, f.h, "agent-worker")
	var crewSlug string
	if err := f.h.db.QueryRowContext(context.Background(), `SELECT slug FROM crews WHERE id = ?`, f.crew).Scan(&crewSlug); err != nil || crewSlug == f.crew {
		t.Fatalf("crew slug = %q err %v", crewSlug, err)
	}
	propose := func(key, assignee string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		r.internalProposalCreate(rr, httptest.NewRequest("POST", "/", jsonBody(map[string]any{"workspace_id": f.workspace, "agent_id": f.agent, "run_id": f.run, "operation_key": key, "title": "Plan",
			"items": []chatentities.ProposalItem{{ID: "a", Title: "One", CrewID: crewSlug, AssigneeID: &assignee, Priority: "none", Selected: true}}})))
		return rr
	}
	for i := 0; i < 2; i++ { // the second call is a retry under the same key
		rr := propose("by-slug", slug)
		var card ChatCardResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &card); err != nil || rr.Code != 201 {
			t.Fatalf("status = %d err %v body=%s", rr.Code, err, rr.Body)
		}
		item := card.Proposal.Items[0]
		if item.CrewID != f.crew || item.AssigneeID == nil || *item.AssigneeID != "agent-worker" {
			t.Errorf("item = %+v, want ids of the crew and the agent", item)
		}
	}
	if rr := propose("unknown", "nobody"); rr.Code != 400 || !strings.Contains(rr.Body.String(), "nobody") {
		t.Errorf("unknown assignee: status = %d body=%s, want 400 that names it", rr.Code, rr.Body)
	}
}
