package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// Joining a crew gives rights and takes none, so an agent at work keeps the
// document it already uses. Leaving one, also with an immediate return, ends
// the use: the run was let in with rights that were taken away.
func TestMembershipChangedWhileTheAgentWorks(t *testing.T) {
	type rig = craftCreateRig
	const join = `INSERT INTO crew_members(id,crew_id,user_id) VALUES(?,?,?)`
	leave := func(t *testing.T, r *rig) { mustExec(t, r.db, `DELETE FROM crew_members WHERE id='member-before'`) }
	comeBack := func(t *testing.T, r *rig) {
		leave(t, r)
		mustExec(t, r.db, join, "member-again", "crew-before", r.a.HumanUserID)
	}
	newCrew := func(t *testing.T, r *rig) {
		mustExec(t, r.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-new',?,'New','crew-new')`, r.a.WorkspaceID)
	}
	joinNew := func(t *testing.T, r *rig) {
		newCrew(t, r)
		mustExec(t, r.db, join, "member-new", "crew-new", r.a.HumanUserID)
	}
	move := func(t *testing.T, r *rig) {
		newCrew(t, r)
		mustExec(t, r.db, `UPDATE crew_members SET crew_id='crew-new' WHERE id='member-before'`)
	}
	deleteCrew := func(t *testing.T, r *rig) {
		h := NewCrewHandler(r.db, newTestLogger())
		h.policyJournal = r.f.pages.journal
		w := httptest.NewRecorder()
		h.Delete(w, crewDeleteReq("colleague", r.a.WorkspaceID, "crew-before"))
		if w.Code != 200 {
			t.Fatalf("delete the crew: %d %s", w.Code, w.Body)
		}
	}
	type setup func(t *testing.T, r *rig, page string)
	agentGrant := func(t *testing.T, r *rig, page, issuer string) {
		mustExec(t, r.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'agent',?,'write',?)`, page, r.a.AgentID, issuer)
	}
	folder := func(t *testing.T, r *rig, page, owner string) {
		mustExec(t, r.db, `INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,created_at,updated_at) VALUES('folder-before',?,'before','Before',?,'2027-01-01','2027-01-01')`, r.a.WorkspaceID, owner)
		mustExec(t, r.db, `UPDATE pages SET private_audience=0,folder_id='folder-before' WHERE id=?`, page)
		agentGrant(t, r, page, r.a.HumanUserID)
	}
	type scenario struct {
		before setup
		change func(t *testing.T, r *rig)
		keeps  bool
	}
	cases := map[string]scenario{
		"joins a new crew": {keeps: true, change: joinNew},
		"joins one after sharing with the agent": {keeps: true, change: joinNew, before: func(t *testing.T, r *rig, page string) {
			agentGrant(t, r, page, r.a.HumanUserID)
		}},
		"leaves a crew":            {keeps: true, change: leave},
		"leaves and returns":       {keeps: true, change: comeBack},
		"is moved to another crew": {keeps: true, change: move},
		"has the crew deleted":     {keeps: true, change: deleteCrew},
		"has a new one made and deleted": {keeps: true, change: func(t *testing.T, r *rig) {
			joinNew(t, r)
			mustExec(t, r.db, `UPDATE crew_members SET crew_id='crew-before' WHERE id='member-before'`)
			deleteCrew(t, r)
		}},
		"leaves the crew of another document": {keeps: true, change: leave, before: func(t *testing.T, r *rig, page string) {
			mustExec(t, r.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES('other-page',?,'other','Other','crew-before','{}')`, r.a.WorkspaceID)
			agentGrant(t, r, "other-page", r.a.HumanUserID)
		}},
		"loses the role and gets it back": {change: func(t *testing.T, r *rig) {
			mustExec(t, r.db, `UPDATE workspace_members SET role='VIEWER' WHERE workspace_id=? AND user_id=?`, r.a.WorkspaceID, r.a.HumanUserID)
			mustExec(t, r.db, `UPDATE workspace_members SET role='OWNER' WHERE workspace_id=? AND user_id=?`, r.a.WorkspaceID, r.a.HumanUserID)
		}},
		"is suspended and let back": {change: func(t *testing.T, r *rig) {
			mustExec(t, r.db, `UPDATE users SET suspended_at='2027-01-01T00:00:00Z' WHERE id=?`, r.a.HumanUserID)
			mustExec(t, r.db, `UPDATE users SET suspended_at=NULL WHERE id=?`, r.a.HumanUserID)
		}},
	}
	// Every way a crew gives something on this document. An agent in a chat does
	// not write a crew's own document at all; those are in the tests of a person's
	// open document and of the counters.
	for through, before := range map[string]setup{
		"it is shared with": func(t *testing.T, r *rig, page string) {
			mustExec(t, r.db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
			agentGrant(t, r, page, r.a.HumanUserID)
			mustExec(t, r.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'crew','crew-before','read',?)`, page, r.a.HumanUserID)
		},
		"that owns its folder": func(t *testing.T, r *rig, page string) { folder(t, r, page, "crew-before") },
		"its folder names": func(t *testing.T, r *rig, page string) {
			folder(t, r, page, r.a.CrewID)
			mustExec(t, r.db, `INSERT INTO page_folder_acl(folder_id,subject_type,subject_id,can_write,set_at) VALUES('folder-before','crew','crew-before',1,'2027-01-01')`)
		},
		"that owns a panel on it": func(t *testing.T, r *rig, page string) {
			mustExec(t, r.db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
			agentGrant(t, r, page, r.a.HumanUserID)
			mustExec(t, r.db, `INSERT INTO page_panels(id,page_id,panel_id,schema,owner_crew_id,producer_kind,producer_ref,sla_seconds) VALUES('panel-before',?,'panel','metric.v1','crew-before','script','fixture',60)`, page)
		},
	} {
		cases["leaves the crew "+through] = scenario{before: before, change: leave}
		cases["leaves the crew "+through+" and returns"] = scenario{before: before, change: comeBack}
		cases["is moved from the crew "+through] = scenario{before: before, change: move}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, page := laterMessage{}.start(t, "word", nil)
			mustExec(t, r.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-before',?,'Before','crew-before')`, r.a.WorkspaceID)
			mustExec(t, r.db, join, "member-before", "crew-before", r.a.HumanUserID)
			mustExec(t, r.db, `INSERT INTO users(id,email) VALUES('colleague','colleague@example.test')`)
			mustExec(t, r.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('colleague-member',?,'colleague','OWNER')`, r.a.WorkspaceID)
			mustExec(t, r.db, join, "member-colleague", "crew-before", "colleague")
			if tc.before != nil {
				tc.before(t, r, page)
			}
			if w := r.write("later-run", page, 1, "change"); w.Code != 200 {
				t.Fatalf("before: %d %s", w.Code, w.Body)
			}
			tc.change(t, r)
			w := r.write("later-run", page, 2, "after")
			if tc.keeps && w.Code != 200 {
				t.Fatalf("after: %d %s", w.Code, w.Body)
			}
			if !tc.keeps && (w.Code/100 != 4 || !strings.Contains(w.Body.String(), `"reason":`)) {
				t.Fatalf("still writes: %d %s", w.Code, w.Body)
			}
		})
	}
}
