package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Deleting an issue with sub-issues used to answer 500, and so did deleting a
// crew when another crew had a sub-issue of one of its issues. The sub-issues
// stay, as issues of their own.
func TestDeleteParentIssue_SubIssuesStay(t *testing.T) {
	for name, remove := range map[string]func(f startFixture) http.HandlerFunc{
		"issue":   func(f startFixture) http.HandlerFunc { return NewIssueHandler(f.h.db, nil, nil, f.h.logger).Delete },
		"mission": func(f startFixture) http.HandlerFunc { return NewMissionHandler(f.h.db, nil, nil, f.h.logger).Delete },
		"crew":    func(f startFixture) http.HandlerFunc { return NewCrewHandler(f.h.db, f.h.logger).Delete },
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartFixture(t)
			_, _, abroad := seedSiblingCrewBIssue(t, f.h.db, f.workspace, "REVIEW")
			own := f.addIssue(t, "ENG-2", "agent-worker")
			grandchild := f.addIssue(t, "ENG-3", "agent-worker")
			other := f.addIssue(t, "ENG-4", "agent-worker")
			bystander := f.addIssue(t, "ENG-5", "agent-worker")
			execOrFatal(t, f.h.db, `UPDATE missions SET parent_issue_id=? WHERE identifier IN (?,'ENG-2')`, f.issue, abroad)
			execOrFatal(t, f.h.db, `UPDATE missions SET parent_issue_id=? WHERE id=?`, own, grandchild)
			execOrFatal(t, f.h.db, `UPDATE missions SET parent_issue_id=? WHERE id=?`, other, bystander)
			execOrFatal(t, f.h.db, `UPDATE missions SET status='CANCELLED' WHERE id=?`, f.issue)

			req := withWorkspaceUser(httptest.NewRequest(http.MethodDelete, "/x", nil), f.user, f.workspace, "OWNER")
			req.SetPathValue("crewId", f.crew)
			req.SetPathValue("identifier", "ENG-1")
			req.SetPathValue("missionId", f.issue)
			rr := httptest.NewRecorder()
			remove(f)(rr, req)
			if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s", rr.Code, rr.Body)
			}
			if left := f.text(t, `SELECT COUNT(*) FROM missions WHERE id=?`, f.issue); left != "0" {
				t.Fatal("the issue is still there")
			}
			if got := f.text(t, `SELECT status||' '||COALESCE(parent_issue_id,'none') FROM missions WHERE identifier=?`, abroad); got != "REVIEW none" {
				t.Errorf("the sub-issue of the other crew is %q", got)
			}
			if name == "crew" {
				return
			}
			if got := f.text(t, `SELECT COALESCE(parent_issue_id,'none') FROM missions WHERE id=?`, own); got != "none" {
				t.Errorf("parent of the sub-issue = %q", got)
			}
			if f.text(t, `SELECT parent_issue_id FROM missions WHERE id=?`, grandchild) != own || f.text(t, `SELECT parent_issue_id FROM missions WHERE id=?`, bystander) != other {
				t.Error("another issue lost its parent")
			}
		})
	}
}

// An issue that may not be deleted keeps its sub-issues.
func TestDeleteParentIssue_ARefusedDeleteKeepsTheSubIssues(t *testing.T) {
	f := newStartFixture(t)
	child := f.addIssue(t, "ENG-2", "agent-worker")
	execOrFatal(t, f.h.db, `UPDATE missions SET parent_issue_id=? WHERE id=?`, f.issue, child)
	execOrFatal(t, f.h.db, `UPDATE missions SET status='REVIEW' WHERE id=?`, f.issue)
	req := withWorkspaceUser(httptest.NewRequest(http.MethodDelete, "/x", nil), f.user, f.workspace, "OWNER")
	req.SetPathValue("crewId", f.crew)
	req.SetPathValue("identifier", "ENG-1")
	rr := httptest.NewRecorder()
	NewIssueHandler(f.h.db, nil, nil, f.h.logger).Delete(rr, req)
	if rr.Code < 400 || rr.Code >= 500 {
		t.Fatalf("delete = %d %s", rr.Code, rr.Body)
	}
	if got := f.text(t, `SELECT COALESCE(parent_issue_id,'none') FROM missions WHERE id=?`, child); got != f.issue {
		t.Errorf("parent = %q", got)
	}
}
