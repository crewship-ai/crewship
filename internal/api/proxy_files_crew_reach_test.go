package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A crew's files hold every chat attachment its agents were given, private
// chats included. Only people enrolled in the crew and workspace OWNERs/ADMINs
// may list or fetch them; any other member is told why (403 crew_members_only)
// and no request reaches crewshipd.
func TestCrewFilesReachOnlyCrewMembersAndAdmins(t *testing.T) {
	h, userID, wsID, crewID, agentID, calls := covPFRig(t)
	const attachment = "attachments/chat-1/att-1/offer.xlsx"
	doors := []struct {
		name string
		call func(*http.Request) *httptest.ResponseRecorder
		url  string
	}{
		{"agent list", func(r *http.Request) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			r.SetPathValue("agentId", agentID)
			h.AgentFiles(rr, r)
			return rr
		}, "/x?recursive=true"},
		{"agent download", func(r *http.Request) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			r.SetPathValue("agentId", agentID)
			h.AgentFileDownload(rr, r)
			return rr
		}, "/x?path=" + attachment},
		{"crew list", func(r *http.Request) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			r.SetPathValue("crewId", crewID)
			h.CrewFiles(rr, r)
			return rr
		}, "/x"},
		{"crew download", func(r *http.Request) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			r.SetPathValue("crewId", crewID)
			h.CrewFileDownload(rr, r)
			return rr
		}, "/x?path=" + crewID + "/pf-agent/" + attachment},
		{"container files", func(r *http.Request) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			r.SetPathValue("agentId", agentID)
			h.AgentContainerFiles(rr, r)
			return rr
		}, "/x"},
		{"git log", func(r *http.Request) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			r.SetPathValue("agentId", agentID)
			h.AgentGitLog(rr, r)
			return rr
		}, "/x"},
		{"home folders", func(r *http.Request) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			r.SetPathValue("crewId", crewID)
			h.CrewHomeFolders(rr, r)
			return rr
		}, "/x"},
	}
	for _, role := range []string{"MEMBER", "MANAGER", "VIEWER"} {
		for _, d := range doors {
			before := len(*calls)
			rr := d.call(withWorkspaceUser(httptest.NewRequest("GET", d.url, nil), userID, wsID, role))
			if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "crew_members_only") {
				t.Fatalf("%s outside the crew, %s: status %d, want 403 crew_members_only; body=%s", role, d.name, rr.Code, rr.Body.String())
			}
			if len(*calls) != before {
				t.Fatalf("%s outside the crew, %s: reached crewshipd", role, d.name)
			}
		}
	}
	for _, role := range []string{"OWNER", "ADMIN"} {
		for _, d := range doors {
			before := len(*calls)
			rr := d.call(withWorkspaceUser(httptest.NewRequest("GET", d.url, nil), userID, wsID, role))
			if rr.Code == http.StatusForbidden && len(*calls) == before {
				t.Fatalf("%s, %s: refused before crewshipd; body=%s", role, d.name, rr.Body.String())
			}
		}
	}
	if _, err := h.db.Exec(`INSERT INTO crew_members (id, crew_id, user_id) VALUES ('reach-cm', ?, ?)`, crewID, userID); err != nil {
		t.Fatal(err)
	}
	for _, d := range doors {
		before := len(*calls)
		rr := d.call(withWorkspaceUser(httptest.NewRequest("GET", d.url, nil), userID, wsID, "MEMBER"))
		if rr.Code == http.StatusForbidden && len(*calls) == before {
			t.Fatalf("crew member, %s: refused before crewshipd; body=%s", d.name, rr.Body.String())
		}
	}
}
