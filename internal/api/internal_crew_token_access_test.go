package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A crew-bound internal token is what an agent container holds. These tests
// pin that it cannot act on, or read the work of, another crew through the
// routes that take the other side's id from the caller.

func TestInternalHire_CrewTokenNeedsLinkToTargetCrew(t *testing.T) {
	for _, tc := range []struct {
		name, link, callerLevel string
		wantCode                int
		wantStatus              string
	}{
		{"no link", "", "full", http.StatusForbidden, ""},
		{"link points the other way", "in", "full", http.StatusForbidden, ""},
		{"linked", "out", "full", http.StatusCreated, "IDLE"},
		{"linked, calling crew is guided", "out", "guided", http.StatusAccepted, "PENDING_REVIEW"},
		{"linked, calling crew is strict", "out", "strict", http.StatusForbidden, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			_, ws, target := seedHireCrew(t, db, "full", 5)
			execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug,autonomy_level) VALUES('hire-caller',?,'Caller','hire-caller',?)`, ws, tc.callerLevel)
			from, to := "hire-caller", target
			if tc.link == "in" {
				from, to = to, from
			}
			if tc.link != "" {
				execOrFatal(t, db, `INSERT INTO crew_connections(id,workspace_id,from_crew_id,to_crew_id,direction,status) VALUES('hire-link',?,?,?,'unidirectional','active')`, ws, from, to)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/agents/hire?workspace_id="+ws,
				strings.NewReader(`{"crew_slug":"hire-crew","template_slug":"docs-writer","reason":"help"}`)).
				WithContext(crewBoundCtx1186(ws, "hire-caller"))
			rr := httptest.NewRecorder()
			NewHireInternalAdapter(newHireHandler(t, db)).Hire(rr, req)
			if rr.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.wantCode, rr.Body.String())
			}
			var hired int
			var status string
			if err := db.QueryRow(`SELECT COUNT(*),COALESCE(MAX(status),'') FROM agents WHERE crew_id=?`, target).Scan(&hired, &status); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus || (hired == 1) != (tc.wantStatus != "") {
				t.Errorf("agents in target crew = %d status %q, want status %q", hired, status, tc.wantStatus)
			}
		})
	}
}

func TestInternalAttach_CrewTokenHeldToOwnCrewIssue(t *testing.T) {
	f := newAttachmentFixture(t)
	_, _, foreign := seedSiblingCrewBIssue(t, f.h.db, f.wsID, "BACKLOG")
	attach := func(identifier string) int {
		body, _ := json.Marshal(map[string]string{"workspace_id": f.wsID, "filename": "note.txt", "content_base64": base64.StdEncoding.EncodeToString([]byte("hello"))})
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body))).WithContext(crewBoundCtx1186(f.wsID, f.crewID))
		req.SetPathValue("identifier", identifier)
		rr := httptest.NewRecorder()
		f.internal.Attach(rr, req)
		return rr.Code
	}
	if code := attach(foreign); code != http.StatusForbidden {
		t.Errorf("attach to a sibling crew's issue = %d, want 403", code)
	}
	if code := attach("ENG-1"); code != http.StatusCreated {
		t.Errorf("attach to own crew's issue = %d, want 201", code)
	}
}

func TestInternalAssignmentGet_CrewTokenMustBeParty(t *testing.T) {
	db := setupTestDB(t)
	ws := seedTestWorkspace(t, db, seedTestUser(t, db))
	for _, crew := range []string{"asg-a", "asg-b", "asg-c"} {
		execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,?,?)`, crew, ws, crew, crew)
		execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,?,?,?,?)`, "ag-"+crew, ws, crew, crew, "ag-"+crew)
	}
	execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,origin) VALUES('asg-chat','ag-asg-a',?,'CRON')`, ws)
	execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES('asg-1',?,'asg-chat','ag-asg-a','ag-asg-b','brief','COMPLETED')`, ws)
	h := NewAssignmentHandler(db, nil, nil, "tok", newTestLogger())
	for crew, want := range map[string]int{"asg-a": 200, "asg-b": 200, "asg-c": 404} {
		req := httptest.NewRequest(http.MethodGet, "/x?workspace_id="+ws, nil).WithContext(crewBoundCtx1186(ws, crew))
		req.SetPathValue("assignmentId", "asg-1")
		rr := httptest.NewRecorder()
		h.Get(rr, req)
		if rr.Code != want {
			t.Errorf("crew %s = %d, want %d", crew, rr.Code, want)
		}
	}
}

func TestInternalStandup_WorkspaceTokenCannotNameForeignCrew(t *testing.T) {
	db := setupTestDB(t)
	ws := seedTestWorkspace(t, db, seedTestUser(t, db))
	execOrFatal(t, db, `INSERT INTO workspaces(id,name,slug) VALUES('standup-far','Far','standup-far')`)
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('standup-near',?,'Near','standup-near'),('standup-far-crew','standup-far','Far','standup-far')`, ws)
	h := &QueryHandler{db: db, logger: newTestLogger()}
	for crew, want := range map[string]int{"standup-near": 200, "standup-far-crew": 403} {
		req := httptest.NewRequest(http.MethodGet, "/x?workspace_id="+ws+"&crew_id="+crew, nil).WithContext(crewBoundCtx1186(ws, ""))
		rr := httptest.NewRecorder()
		h.Standup(rr, req)
		if rr.Code != want {
			t.Errorf("crew %s = %d, want %d", crew, rr.Code, want)
		}
	}
}

func TestAgentLogs_NeedManageRole(t *testing.T) {
	routes := map[string]any{"/agents/px-agent/logs": map[string]any{"logs": []any{map[string]any{"msg": "hello"}}}}
	h, user, ws, _, agent := covProxyRig(t, covIPCJSON(t, routes))
	for role, want := range map[string]int{"OWNER": 200, "ADMIN": 200, "MANAGER": 403, "MEMBER": 403, "VIEWER": 403} {
		req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/x", nil), user, ws, role)
		req.SetPathValue("agentId", agent)
		rr := httptest.NewRecorder()
		h.AgentLogs(rr, req)
		if rr.Code != want {
			t.Errorf("%s = %d, want %d", role, rr.Code, want)
		}
	}
}
