package api

import (
	"net/http"
	"strings"
	"testing"
)

// Which sibling issues crew A may read by identifier: those of a crew it is
// linked to in the right direction, and those one of its agents works on.
func TestCrewBoundary_IssueReadScope(t *testing.T) {
	link := func(from, to, direction, status string) string {
		return `INSERT INTO crew_connections (id, workspace_id, from_crew_id, to_crew_id, direction, status, created_at, updated_at)
			VALUES ('link', 'test-workspace-id', '` + from + `', '` + to + `', '` + direction + `', '` + status + `', datetime('now'), datetime('now'))`
	}
	work := func(status string) string {
		return `INSERT INTO chats (id, agent_id, workspace_id, mode, status, started_at, created_at)
				SELECT id, 'agent-a', workspace_id, 'CHAT', 'ACTIVE', datetime('now'), datetime('now') FROM missions WHERE identifier = 'CRB-1';
			INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status, created_at)
				SELECT 'handed', workspace_id, id, 'agent-b', 'agent-a', 'x', '` + status + `', datetime('now') FROM missions WHERE identifier = 'CRB-1'`
	}
	for _, tc := range []struct {
		name, setup string
		allowed     bool
	}{
		{"no link", ``, false},
		{"link from the reader", link("crew-a", "crew-b", "unidirectional", "active"), true},
		{"link only towards the reader", link("crew-b", "crew-a", "unidirectional", "active"), false},
		{"two-way link", link("crew-b", "crew-a", "bidirectional", "active"), true},
		{"inactive link", link("crew-a", "crew-b", "bidirectional", "inactive"), false},
		{"assignee", `UPDATE missions SET assignee_type = 'agent', assignee_id = 'agent-a' WHERE identifier = 'CRB-1'`, true},
		{"delegate", `UPDATE missions SET delegate_agent_id = 'agent-a' WHERE identifier = 'CRB-1'`, true},
		{"running work", work("RUNNING"), true},
		{"finished work", work("COMPLETED"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newCrewBoundaryRig(t)
			if tc.setup != "" {
				if _, err := rig.db.Exec(tc.setup); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{"", "/comments", "/attachments"} {
				rr := rig.call("crew-a", http.MethodGet, "/api/v1/internal/issues/CRB-1"+path, "")
				read := rr.Code == http.StatusOK && strings.Contains(rr.Body.String(), crewBoundaryMarker)
				if read != tc.allowed || (!tc.allowed && rr.Code != http.StatusNotFound) {
					t.Errorf("GET issue%s: %d, read=%v want %v: %s", path, rr.Code, read, tc.allowed, fenceTrim(rr.Body.String()))
				}
			}
		})
	}
}

// A mention over a one-way link hands the issue to an agent whose crew has no
// link back. That crew reads the issue while the work is open and not after.
func TestCrewBoundary_MentionedAgentReadsTheIssue(t *testing.T) {
	f := setupMentionFixture(t)
	t.Setenv("CREWSHIP_INTERNAL_ALLOW_ANY", "false")
	t.Setenv("CREWSHIP_INTERNAL_TRUSTED_PROXIES", "")
	execOrFatal(t, f.db, `INSERT INTO crews (id, workspace_id, name, slug, issue_prefix) VALUES ('crew-other', ?, 'Other', 'other', 'OTH')`, f.wsID)
	seedAgentRow(t, f.db, "agent-other", f.wsID, "crew-other", "Other", "other-agent", "AGENT")
	execOrFatal(t, f.db, `INSERT INTO crew_connections (id, workspace_id, from_crew_id, to_crew_id, direction, status, created_at, updated_at)
		VALUES ('link', ?, ?, 'crew-other', 'unidirectional', 'active', datetime('now'), datetime('now'))`, f.wsID, f.crewID)
	router, err := NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(),
		WithInternalToken(fenceInternalToken), WithOutputBasePath(storageDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	rig := &crewBoundaryRig{router: router, db: f.db, ws: f.wsID}
	expect := func(when string, want int) {
		t.Helper()
		if rr := rig.call("crew-other", http.MethodGet, "/api/v1/internal/issues/"+f.ident, ""); rr.Code != want {
			t.Errorf("%s: %d, want %d: %s", when, rr.Code, want, fenceTrim(rr.Body.String()))
		}
	}
	setWork := func(status string) {
		t.Helper()
		res, err := f.db.Exec(`UPDATE assignments SET status = ? WHERE assigned_to_id = 'agent-other' AND chat_id = ?`, status, f.missionID)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("the mention created %d assignments, want 1", n)
		}
	}
	expect("before the mention", http.StatusNotFound)
	f.comment(t, "please take this "+mentionToken("other", "agent-other"))
	// The fixture has no runtime, so the status the run would hold is set here.
	setWork("RUNNING")
	expect("while the work is open", http.StatusOK)
	setWork("COMPLETED")
	expect("after the work", http.StatusNotFound)
}
