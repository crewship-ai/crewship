package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// --author-agent, and the run-time 400 it was supposed to prevent
// ---------------------------------------------------------------------------
//
// `crewship routine save --author-agent` was advertised in the help text and
// discarded in the client (`_ = authorAgent`), because userSaveRequest had no
// field for it. Every CLI-authored routine therefore had author_agent_id = "",
// and the `crewship` step's issue.comment verb — whose acting agent the
// dispatcher injects from exactly that column — failed at RUN time with
// `400: agent_id is required`. The most useful verb on the step kind was
// unreachable from any CLI-authored routine, and the flag that would have
// fixed it did nothing.
//
// These tests pin both halves: the field is honoured (and validated), and the
// unfixable case is refused at SAVE rather than at 03:00.

// crewshipCommentDef is a routine whose only step is the verb that requires an
// acting agent.
const crewshipCommentDef = `{"name":"comment","steps":[{"id":"report","type":"crewship",` +
	`"action":"issue.comment","args":{"identifier":"ENG-1","body":"the nightly check failed"}}]}`

func authorAgentSaveBody(t *testing.T, slug, crewID, agentID, definition string) string {
	t.Helper()
	body := map[string]any{
		"slug":           slug,
		"name":           slug + " name",
		"definition":     json.RawMessage(definition),
		"author_crew_id": crewID,
		"skip_test_gate": true,
	}
	if agentID != "" {
		body["author_agent_id"] = agentID
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal save body: %v", err)
	}
	return string(b)
}

// The flag's whole point: the id the user names lands on the row, so the
// dispatcher has an agent to inject and issue.comment can work at all.
func TestPipelineSave_HonoursAuthorAgentID(t *testing.T) {
	h, userID, wsID, crewID := covPCHandler(t)

	req := httptest.NewRequest("POST", "/x",
		strings.NewReader(authorAgentSaveBody(t, "attributed", crewID, "covpc_agent", covPCDef("attributed"))))
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Save(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}

	var stored string
	if err := h.db.QueryRow(
		`SELECT COALESCE(author_agent_id, '') FROM pipelines WHERE workspace_id = ? AND slug = ?`,
		wsID, "attributed").Scan(&stored); err != nil {
		t.Fatalf("read author_agent_id: %v", err)
	}
	if stored != "covpc_agent" {
		t.Errorf("author_agent_id = %q, want covpc_agent — the flag is still a no-op", stored)
	}
}

// The saving user does not get to attribute a routine to an agent they cannot
// reach. Same message for "another tenant's agent" and "no such agent", so the
// route is not an existence oracle for ids in a workspace the caller cannot
// read.
func TestPipelineSave_RejectsAuthorAgentOutsideTheAuthorCrew(t *testing.T) {
	h, userID, wsID, crewID := covPCHandler(t)
	otherCrew := seedCrewRow(t, h.db, "covpc_crew_b", wsID, "Other Crew", "other-crew")
	seedAgentRow(t, h.db, "covpc_agent_b", wsID, otherCrew, "Other", "agent_other", "LEAD")

	cases := map[string]string{
		"sibling crew in the same workspace": "covpc_agent_b",
		"no such agent":                      "agt_does_not_exist",
	}
	for name, agentID := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/x",
				strings.NewReader(authorAgentSaveBody(t, "foreign-"+agentID, crewID, agentID, covPCDef("foreign"))))
			req = withWorkspaceUser(req, userID, wsID, "OWNER")
			rr := httptest.NewRecorder()
			h.Save(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), "author crew") {
				t.Errorf("body %q does not say the agent must be in the author crew", rr.Body.String())
			}
		})
	}
}

// The failure this whole change exists to move earlier: a routine that
// comments on an issue with nobody to comment AS must not save. Before the
// gate it saved 201 and then 400'd on every run.
func TestPipelineSave_RefusesIssueCommentWithNoActingAgent(t *testing.T) {
	h, userID, wsID, crewID := covPCHandler(t)

	req := httptest.NewRequest("POST", "/x",
		strings.NewReader(authorAgentSaveBody(t, "nightly", crewID, "", crewshipCommentDef)))
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Save(rr, req)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "--author-agent") {
		t.Errorf("refusal %q does not name the remedy", rr.Body.String())
	}

	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM pipelines WHERE workspace_id = ? AND slug = ?`,
		wsID, "nightly").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("rows = %d, want 0 — the refused routine landed anyway", n)
	}
}

// …and with an acting agent named, the same definition saves. Without this the
// test above would pass against a gate that refused issue.comment outright.
func TestPipelineSave_AcceptsIssueCommentWhenAnActingAgentIsNamed(t *testing.T) {
	h, userID, wsID, crewID := covPCHandler(t)

	req := httptest.NewRequest("POST", "/x",
		strings.NewReader(authorAgentSaveBody(t, "nightly", crewID, "covpc_agent", crewshipCommentDef)))
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Save(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
}

// Renaming a routine does not name its agent: the store keeps the saved one, so
// the gate has to count it. It counts only an agent the caller could name.
func TestPipelineSave_RenameKeepsTheStoredActingAgent(t *testing.T) {
	h, userID, wsID, crewID := covPCHandler(t)
	otherCrew := seedCrewRow(t, h.db, "covpc_crew_rename", wsID, "Other Crew", "other-crew-rename")
	save := func(role, crew, agent, name string) *httptest.ResponseRecorder {
		body := strings.Replace(authorAgentSaveBody(t, "nightly", crew, agent, crewshipCommentDef), "nightly name", name, 1)
		rr := httptest.NewRecorder()
		h.Save(rr, withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(body)), userID, wsID, role))
		return rr
	}
	stored := func() (name, agent string) {
		t.Helper()
		if err := h.db.QueryRow(`SELECT name, COALESCE(author_agent_id, '') FROM pipelines WHERE workspace_id = ? AND slug = 'nightly'`, wsID).Scan(&name, &agent); err != nil {
			t.Fatal(err)
		}
		return name, agent
	}
	if rr := save("OWNER", crewID, "covpc_agent", "First"); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}

	if rr := save("OWNER", crewID, "", "Renamed"); rr.Code != http.StatusCreated {
		t.Fatalf("rename: %d %s", rr.Code, rr.Body)
	}
	if name, agent := stored(); name != "Renamed" || agent != "covpc_agent" {
		t.Fatalf("stored %q by %q", name, agent)
	}

	if rr := save("MEMBER", crewID, "", "By a member"); rr.Code != http.StatusForbidden {
		t.Errorf("member: %d %s", rr.Code, rr.Body)
	}
	if rr := save("OWNER", otherCrew, "", "Moved"); rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("another crew: %d %s", rr.Code, rr.Body)
	}
	if _, err := h.db.Exec(`UPDATE agents SET deleted_at = '2026-01-01T00:00:00Z' WHERE id = 'covpc_agent'`); err != nil {
		t.Fatal(err)
	}
	if rr := save("OWNER", crewID, "", "No agent left"); rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("deleted agent: %d %s", rr.Code, rr.Body)
	}
	if name, _ := stored(); name != "Renamed" {
		t.Errorf("a refused save changed the name to %q", name)
	}
}

// Saving an edit of a deleted routine answers that it was deleted. The gate used
// to speak first, because a deleted routine has no stored agent to keep.
func TestPipelineSave_EditOfADeletedRoutineWithIssueComment(t *testing.T) {
	h, userID, wsID, crewID := covPCHandler(t)
	save := func(role, agent string, edit bool) *httptest.ResponseRecorder {
		t.Helper()
		var body map[string]any
		if err := json.Unmarshal([]byte(authorAgentSaveBody(t, "nightly", crewID, agent, crewshipCommentDef)), &body); err != nil {
			t.Fatal(err)
		}
		if edit {
			body["name"], body["expected"] = "Renamed", map[string]any{"name": "nightly name"}
		}
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		h.Save(rr, withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(string(b))), userID, wsID, role))
		return rr
	}
	if rr := save("OWNER", "covpc_agent", false); rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	if _, err := h.db.Exec(`UPDATE pipelines SET deleted_at = '2026-01-01T00:00:00Z' WHERE workspace_id = ? AND slug = 'nightly'`, wsID); err != nil {
		t.Fatal(err)
	}

	for range 2 { // Saving again must not bring it back either.
		if rr := save("OWNER", "", true); rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "This routine was deleted.") {
			t.Fatalf("edit: %d %s, want 404 saying it was deleted", rr.Code, rr.Body)
		}
	}
	// Somebody who may not save does not learn that it was deleted.
	if rr := save("MEMBER", "", true); rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "deleted") {
		t.Errorf("member: %d %s, want a plain 403", rr.Code, rr.Body)
	}
	// Without expected this is a new routine, and the gate still holds it.
	if rr := save("OWNER", "", false); rr.Code != http.StatusUnprocessableEntity {
		t.Errorf("new routine without an agent: %d %s, want 422", rr.Code, rr.Body)
	}
	var live int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM pipelines WHERE workspace_id = ? AND slug = 'nightly' AND deleted_at IS NULL`, wsID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("live rows = %d, err %v; want none", live, err)
	}
}

// The agent-authored door is held to the same two rules. A sidecar naming an
// agent outside its own author crew is refused, and the acting-agent gate
// applies there too — an agent that authors a commenting routine for a crew
// with no author agent has built the same 03:00 failure.
func TestInternalPipelineSave_ValidatesAuthorAgentAndGatesIssueComment(t *testing.T) {
	h, _, wsID, crewID := covPCHandler(t)
	otherCrew := seedCrewRow(t, h.db, "covpc_crew_c", wsID, "Other Crew", "other-crew-c")
	seedAgentRow(t, h.db, "covpc_agent_c", wsID, otherCrew, "Other", "agent_other_c", "LEAD")

	internalBody := func(slug, agentID, definition string) string {
		b, _ := json.Marshal(map[string]any{
			"workspace_id":    wsID,
			"slug":            slug,
			"name":            slug,
			"definition":      json.RawMessage(definition),
			"author_crew_id":  crewID,
			"author_agent_id": agentID,
		})
		return string(b)
	}

	t.Run("author agent outside the author crew", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/x",
			strings.NewReader(internalBody("i-foreign", "covpc_agent_c", covPCDef("i-foreign"))))
		rr := httptest.NewRecorder()
		h.InternalSave(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("issue.comment with no author agent", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/x",
			strings.NewReader(internalBody("i-nightly", "", crewshipCommentDef)))
		rr := httptest.NewRecorder()
		h.InternalSave(rr, req)
		if rr.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422; body=%s", rr.Code, rr.Body.String())
		}
		// 422 is also what the test-run gate answers, so assert on the reason —
		// otherwise this passes against the bug.
		if !strings.Contains(rr.Body.String(), "acting agent") {
			t.Errorf("refusal %q is not the acting-agent gate", rr.Body.String())
		}
	})
}
