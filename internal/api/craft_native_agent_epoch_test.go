package api

import (
	"testing"
)

// Work elsewhere in the workspace moves the workspace's authority revision,
// not the rights to this document: the running agent keeps its access, which
// every call derives again.
func TestChatRunSheetSurvivesUnrelatedWorkspaceChanges(t *testing.T) {
	for name, change := range map[string]func(*chatRunSheetRig){
		"a colleague creates a page": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('colleague-page',?,'colleague-page','x',?,'{}')`, r.a.WorkspaceID, r.f.rig.adminID)
		},
		"the person creates a page": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,private_audience) VALUES('person-page',?,'person-page','x',?,'{}',1)`, r.a.WorkspaceID, r.a.HumanUserID)
		},
		// The agent's crew gives nothing on the person's own document: an agent
		// works on it also for somebody who was never in that crew.
		"the person leaves the agent's crew": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `DELETE FROM crew_members WHERE crew_id=? AND user_id=?`, r.a.CrewID, r.a.HumanUserID)
		},
		"another page changes its audience": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id='sheet-second'`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChatRunSheetRig(t, true, "sheet-own")
			mustExec(t, r.f.rig.db, `INSERT OR IGNORE INTO crew_members(id,crew_id,user_id,role) VALUES('epoch-member',?,?,'MEMBER')`, r.a.CrewID, r.a.HumanUserID)
			e, err := r.attach(t)
			if err != nil {
				t.Fatal(err)
			}
			revision := func() (n int64) {
				if err := r.f.rig.db.QueryRow(`SELECT authority_revision FROM workspaces WHERE id=?`, r.a.WorkspaceID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return
			}
			before := revision()
			change(r)
			if revision() == before {
				t.Fatal("the change did not move the workspace revision, so this proves nothing")
			}
			if err = r.check(e); err != nil {
				t.Fatalf("an unrelated change ended the access: %v", err)
			}
		})
	}
}

// A right taken away and given back before the next call is still a right
// taken away: the captured access does not come back to life with it.
func TestChatRunSheetRevokedAndRestoredStaysRevoked(t *testing.T) {
	seedMember := func(r *chatRunSheetRig) {
		mustExec(t, r.f.rig.db, `INSERT OR IGNORE INTO crew_members(id,crew_id,user_id,role) VALUES('epoch-member',?,?,'MEMBER')`, r.a.CrewID, r.a.HumanUserID)
	}
	seedGrant := func(r *chatRunSheetRig) {
		mustExec(t, r.f.rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES('sheet-own','user',?,'write',?,datetime('now'))`, r.a.HumanUserID, r.f.rig.adminID)
	}
	for name, change := range map[string]func(*chatRunSheetRig){
		"owner": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `UPDATE pages SET owner_user_id=? WHERE id='sheet-own'`, r.f.rig.adminID)
			mustExec(t, r.f.rig.db, `UPDATE pages SET owner_user_id=? WHERE id='sheet-own'`, r.a.HumanUserID)
		},
		"audience": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id='sheet-own'`)
			mustExec(t, r.f.rig.db, `UPDATE pages SET private_audience=1 WHERE id='sheet-own'`)
		},
		"membership": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `UPDATE workspace_members SET access_mode='restricted' WHERE workspace_id=? AND user_id=?`, r.a.WorkspaceID, r.a.HumanUserID)
			mustExec(t, r.f.rig.db, `UPDATE workspace_members SET access_mode='trusted' WHERE workspace_id=? AND user_id=?`, r.a.WorkspaceID, r.a.HumanUserID)
		},
		"membership of the crew it is shared with": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `DELETE FROM crew_members WHERE crew_id=? AND user_id=?`, r.a.CrewID, r.a.HumanUserID)
			seedMember(r)
		},
		"direct grant": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `DELETE FROM page_grants WHERE page_id='sheet-own'`)
			seedGrant(r)
		},
		"crew policy": func(r *chatRunSheetRig) {
			mustExec(t, r.f.rig.db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=? AND crew_id=?`, r.a.WorkspaceID, r.a.CrewID)
			mustExec(t, r.f.rig.db, `INSERT INTO workspace_artifact_creation_crews(workspace_id,crew_id) VALUES(?,?)`, r.a.WorkspaceID, r.a.CrewID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChatRunSheetRig(t, true, "sheet-own")
			seedMember(r)
			seedGrant(r)
			if name == "membership of the crew it is shared with" {
				mustExec(t, r.f.rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('sheet-own','crew',?,'read',?)`, r.a.CrewID, r.a.HumanUserID)
			}
			e, err := r.attach(t)
			if err != nil {
				t.Fatal(err)
			}
			change(r)
			if err = r.check(e); err == nil {
				t.Fatal("the access came back with the restored right")
			}
		})
	}
}
