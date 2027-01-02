package api

import (
	"strings"
	"testing"
)

// Joining a crew gives rights and takes none, so an agent at work keeps the
// document it already uses. Leaving one, also with an immediate return, ends
// the use: the run was let in with rights that were taken away.
func TestMembershipChangedWhileTheAgentWorks(t *testing.T) {
	const join = `INSERT INTO crew_members(id,crew_id,user_id) VALUES(?,?,?)`
	for name, tc := range map[string]struct {
		granted bool
		change  func(t *testing.T, r *craftCreateRig, user string)
		keeps   bool
	}{
		"joins a new crew": {keeps: true, change: func(t *testing.T, r *craftCreateRig, user string) {
			mustExec(t, r.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-new',?,'New','crew-new')`, r.a.WorkspaceID)
			mustExec(t, r.db, join, "member-new", "crew-new", user)
		}},
		"joins one after sharing with the agent": {granted: true, keeps: true, change: func(t *testing.T, r *craftCreateRig, user string) {
			mustExec(t, r.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-new',?,'New','crew-new')`, r.a.WorkspaceID)
			mustExec(t, r.db, join, "member-new", "crew-new", user)
		}},
		"leaves a crew": {change: func(t *testing.T, r *craftCreateRig, user string) {
			mustExec(t, r.db, `DELETE FROM crew_members WHERE id='member-before'`)
		}},
		"leaves and returns": {change: func(t *testing.T, r *craftCreateRig, user string) {
			mustExec(t, r.db, `DELETE FROM crew_members WHERE id='member-before'`)
			mustExec(t, r.db, join, "member-again", "crew-before", user)
		}},
		"is moved to another crew": {change: func(t *testing.T, r *craftCreateRig, user string) {
			mustExec(t, r.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-new',?,'New','crew-new')`, r.a.WorkspaceID)
			mustExec(t, r.db, `UPDATE crew_members SET crew_id='crew-new' WHERE id='member-before'`)
		}},
		"loses the role and gets it back": {change: func(t *testing.T, r *craftCreateRig, user string) {
			mustExec(t, r.db, `UPDATE workspace_members SET role='VIEWER' WHERE workspace_id=? AND user_id=?`, r.a.WorkspaceID, user)
			mustExec(t, r.db, `UPDATE workspace_members SET role='OWNER' WHERE workspace_id=? AND user_id=?`, r.a.WorkspaceID, user)
		}},
		"is suspended and let back": {change: func(t *testing.T, r *craftCreateRig, user string) {
			mustExec(t, r.db, `UPDATE users SET suspended_at='2027-01-01T00:00:00Z' WHERE id=?`, user)
			mustExec(t, r.db, `UPDATE users SET suspended_at=NULL WHERE id=?`, user)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, page := laterMessage{}.start(t, "word", nil)
			user := r.a.HumanUserID
			mustExec(t, r.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-before',?,'Before','crew-before')`, r.a.WorkspaceID)
			mustExec(t, r.db, join, "member-before", "crew-before", user)
			if tc.granted {
				mustExec(t, r.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'agent',?,'write',?)`, page, r.a.AgentID, user)
			}
			if w := r.write("later-run", page, 1, "change"); w.Code != 200 {
				t.Fatalf("before: %d %s", w.Code, w.Body)
			}
			tc.change(t, r, user)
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
