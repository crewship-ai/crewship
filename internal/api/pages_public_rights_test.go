package api

// Who may mark a panel public, and whose mark a public link follows
// (docs/specs/pages.md §7.3.2 rules 2 and 3).

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const publicInternalSecret = "SECRET-QUEUE-DEPTH-91"

// publicPanelsBody is a PATCH of the fixture's panels, edited by replace pairs.
func publicPanelsBody(slug string, edits ...string) string {
	body := pagesPublicSpecBody(slug)
	return `{` + strings.NewReplacer(edits...).Replace(body[strings.Index(body, `"panels"`):])
}

// newPublicRightsRig is a crew-owned page with one public and one internal
// panel and a live link. bob (role) and mia (a MANAGER) are in the crew.
func newPublicRightsRig(t *testing.T, role string) (rig *pageRefreshRig, shown func() (public, internal bool)) {
	t.Helper()
	ph, _, _, ws, owner := newPagesPublicFixture(t, "uzaverka")
	h := ph.PageHandler
	pagesExec(t, h, `UPDATE pages SET owner_user_id = NULL, owner_crew_id = 'crew-lookout'`)
	for id, r := range map[string]string{"bob": role, "mia": "MANAGER"} {
		pagesMember(t, h, ws, id, r)
		pagesExec(t, h, `INSERT INTO crew_members (id, crew_id, user_id) VALUES (?, 'crew-lookout', ?)`, "cm-"+id, id)
	}
	pagesExec(t, h, `INSERT INTO page_grants (page_id, subject_type, subject_id, level, granted_by_user_id) SELECT id, 'user', ?, 'write', ? FROM pages WHERE slug = 'uzaverka'`, owner, owner)
	token := pagesTokenOf(t, pagesPublish(t, ph, ws, owner, "uzaverka", `{}`))
	return &pageRefreshRig{h: h, wsID: ws, userID: owner}, func() (bool, bool) {
		t.Helper()
		body := pagesPublicGet(t, ph, token).Body.String()
		return strings.Contains(body, `"verejny"`), strings.Contains(body, publicInternalSecret)
	}
}

func publicPatchAs(t *testing.T, rig *pageRefreshRig, user, role, body string, want int) string {
	t.Helper()
	req := pagesHumanRequest(t, "PATCH", "/api/v1/pages/uzaverka", rig.wsID, user, role, body)
	req.SetPathValue("slug", "uzaverka")
	rr := newRecorderFor(rig.h.Update, req)
	ruleWantCode(t, "patch by "+user, rr, want)
	return rr.Body.String()
}

func wantShown(t *testing.T, what string, shown func() (bool, bool), public, internal bool) {
	t.Helper()
	if p, i := shown(); p != public || i != internal {
		t.Fatalf("%s: the link shows public=%v internal=%v, want %v and %v", what, p, i, public, internal)
	}
}

const publicMarkInternal = `"id": "interni"`

func TestPublicRights_MarkingAPanelNeedsThePublishRight(t *testing.T) {
	widen := publicPanelsBody("uzaverka", publicMarkInternal, `"public": true, `+publicMarkInternal)
	for _, role := range []string{"MEMBER", "VIEWER"} {
		t.Run(role, func(t *testing.T) {
			rig, shown := newPublicRightsRig(t, role)
			wantShown(t, "before", shown, true, false)
			if msg := publicPatchAs(t, rig, "bob", role, widen, http.StatusForbidden); !strings.Contains(msg, "workspace admin") {
				t.Errorf("the refusal does not say who can do it: %s", msg)
			}
			wantShown(t, "after the refusal", shown, true, false)
			publicPatchAs(t, rig, "mia", "MANAGER", widen, http.StatusOK)
			wantShown(t, "after a crew manager", shown, true, true)
		})
	}
}

// The approval covers where the panel's data comes from, not only its id.
func TestPublicRights_ChangingTheSourceNeedsApproval(t *testing.T) {
	for name, edit := range map[string][2]string{
		"producer": {`script/watch-services.sh`, `script/other.sh`},
		"owner":    {`crew/lookout`, `crew/second`},
		"schema":   {`status.v1`, `narrative.v1`},
	} {
		t.Run(name, func(t *testing.T) {
			rig, shown := newPublicRightsRig(t, "MEMBER")
			pagesExec(t, rig.h, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-second', ?, 'Second', 'second')`, rig.wsID)
			for _, id := range []string{"bob", "mia"} {
				pagesExec(t, rig.h, `INSERT INTO crew_members (id, crew_id, user_id) VALUES (?, 'crew-second', ?)`, "cm2-"+id, id)
			}
			// The first panel is the public one.
			body := strings.Replace(publicPanelsBody("uzaverka"), edit[0], edit[1], 1)
			publicPatchAs(t, rig, "bob", "MEMBER", body, http.StatusForbidden)
			wantShown(t, "after the refusal", shown, true, false)
			// Without `public` the same change is an ordinary edit.
			publicPatchAs(t, rig, "bob", "MEMBER", strings.Replace(body, `"public": true`, `"public": false`, 1), http.StatusOK)
			if public, _ := shown(); public {
				t.Fatal("a panel no longer marked public is on the link")
			}
			publicPatchAs(t, rig, "mia", "MANAGER", body, http.StatusOK)
			wantShown(t, "after a crew manager", shown, true, false)
		})
	}
}

func TestPublicRights_UnrelatedEditsNeitherPublishNorUnpublish(t *testing.T) {
	rig, shown := newPublicRightsRig(t, "VIEWER")
	publicPatchAs(t, rig, "bob", "VIEWER", `{"name":"Renamed"}`, http.StatusOK)
	publicPatchAs(t, rig, "bob", "VIEWER", publicPanelsBody("uzaverka", publicMarkInternal, `"icon": "", `+publicMarkInternal, `script/watch-queue.sh`, `script/queue2.sh`), http.StatusOK)
	wantShown(t, "after edits by a viewer", shown, true, false)
	publicPatchAs(t, rig, "mia", "MANAGER", `{"name":"Again"}`, http.StatusOK)
	wantShown(t, "after a manager's rename", shown, true, false)
}

func TestPublicRights_RollbackToAPublicPanel(t *testing.T) {
	rig, shown := newPublicRightsRig(t, "MEMBER") // version 1 marks verejny
	publicPatchAs(t, rig, "bob", "MEMBER", publicPanelsBody("uzaverka", `"public": true`, `"public": false`), http.StatusOK)
	wantShown(t, "unmarked", shown, false, false)
	for user, role := range map[string]string{"bob": "MEMBER", "mia": "MANAGER"} {
		ruleWantCode(t, user, ruleRollbackAs(t, rig.h, rig.wsID, user, role, "uzaverka", 1), http.StatusOK)
		wantShown(t, "restored by "+user, shown, false, false)
	}
	held := rulesOnHoldIn(t, "read", ruleGetSlugAs(t, rig, "uzaverka", "mia", "MANAGER"))
	publicPatchAs(t, rig, "bob", "MEMBER", ruleApproval(held...), http.StatusForbidden)
	wantShown(t, "after the refusal", shown, false, false)
	publicPatchAs(t, rig, "mia", "MANAGER", ruleApproval(held...), http.StatusOK)
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM page_rule_authors WHERE kind = 'public' AND set_by_user_id = 'mia'`); n != 1 {
		t.Fatal("the restored panel is not approved by the person who allowed it")
	}
}

// The link itself belongs to the OWNER throughout; the panel follows mia.
func TestPublicRights_TheLinkFollowsThePersonWhoMarkedThePanel(t *testing.T) {
	widen := publicPanelsBody("uzaverka", publicMarkInternal, `"public": true, `+publicMarkInternal)
	for name, change := range map[string][2]string{
		"suspended": {`UPDATE users SET suspended_at = datetime('now') WHERE id = 'mia'`, `UPDATE users SET suspended_at = NULL WHERE id = 'mia'`},
		"demoted":   {`UPDATE workspace_members SET role = 'MEMBER' WHERE user_id = 'mia'`, `UPDATE workspace_members SET role = 'MANAGER' WHERE user_id = 'mia'`},
	} {
		t.Run(name, func(t *testing.T) {
			rig, shown := newPublicRightsRig(t, "MEMBER")
			publicPatchAs(t, rig, "mia", "MANAGER", widen, http.StatusOK)
			wantShown(t, "marked", shown, true, true)
			pagesExec(t, rig.h, change[0])
			wantShown(t, name, shown, true, false)
			publicPatchAs(t, rig, "bob", "MEMBER", widen, http.StatusOK)
			publicPatchAs(t, rig, rig.userID, "OWNER", `{"name":"Renamed"}`, http.StatusOK)
			wantShown(t, name+", after edits", shown, true, false)
			pagesExec(t, rig.h, change[1])
			wantShown(t, "back", shown, true, true)
			pagesExec(t, rig.h, change[0])
			held := rulesOnHoldIn(t, "read", ruleGetSlugAs(t, rig, "uzaverka", rig.userID, "OWNER"))
			publicPatchAs(t, rig, rig.userID, "OWNER", ruleApproval(held...), http.StatusOK)
			wantShown(t, "approved by the owner", shown, true, true)
		})
	}
}

// Marks saved before authors were recorded follow the page's history.
func TestPublicRights_MarksWithoutARecordedAuthor(t *testing.T) {
	for name, tc := range map[string]struct {
		history string
		shown   bool
	}{
		"marked by the owner":           {`UPDATE page_versions SET seq = seq`, true},
		"owner, history trimmed":        {`UPDATE page_versions SET seq = seq + 60`, true},
		"marked by a member":            {`UPDATE page_versions SET author_user_id = 'bob'`, false},
		"nobody on record":              {`UPDATE page_versions SET author_user_id = NULL`, false},
		"another producer was approved": {`UPDATE page_versions SET spec_json = replace(spec_json, 'watch-services.sh', 'old.sh')`, false},
	} {
		t.Run(name, func(t *testing.T) {
			rig, shown := newPublicRightsRig(t, "MEMBER")
			pagesExec(t, rig.h, tc.history)
			pagesExec(t, rig.h, `DELETE FROM page_rule_authors`)
			wantShown(t, "before a save", shown, tc.shown, false)
			publicPatchAs(t, rig, "bob", "MEMBER", `{"name":"Renamed"}`, http.StatusOK)
			wantShown(t, "after a rename", shown, tc.shown, false)
		})
	}
}

// With the introducing version gone, the mark follows anyone in the run who may
// publish now, before and after a save writes the row. If nobody may, the page's
// managers hear about it once, however often the link is opened.
func TestPublicRights_TrimmedHistoryFollowsAnyoneWhoMayPublish(t *testing.T) {
	rig, shown := newPublicRightsRig(t, "MEMBER")
	publicPatchAs(t, rig, "mia", "MANAGER", `{"name":"Second"}`, http.StatusOK)
	publicPatchAs(t, rig, "bob", "MEMBER", `{"name":"Third"}`, http.StatusOK)
	pagesExec(t, rig.h, `UPDATE page_versions SET author_user_id = 'bob' WHERE seq = 1`)
	pagesExec(t, rig.h, `UPDATE page_versions SET seq = seq + 60`)
	pagesExec(t, rig.h, `DELETE FROM page_rule_authors`)
	wantShown(t, "before a save", shown, true, false)
	publicPatchAs(t, rig, "bob", "MEMBER", `{"name":"Fourth"}`, http.StatusOK)
	wantShown(t, "after a save", shown, true, false)
	if n := ruleInboxNotices(t, rig.h); n != 0 {
		t.Fatalf("notices while the panel is shown = %d", n)
	}
	pagesExec(t, rig.h, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-owner', 'crew-lookout', ?)`, rig.userID)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = 'mia'`)
	wantShown(t, "suspended", shown, false, false)
	wantShown(t, "opened again", shown, false, false)
	if got := ruleNoticeTargets(t, rig.h); got != rig.userID {
		t.Fatalf("notice went to %q, want once to %q", got, rig.userID)
	}
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM audit_logs WHERE action = 'page.rule_held'`); n != 1 {
		t.Fatalf("audit entries = %d, want one for the stop", n)
	}
	if spy, ok := rig.h.journal.(*pagesJournalSpy); !ok || spy.firstOfType(journalPageRuleHeld) == nil {
		t.Fatal("a public panel that stopped counting left no journal entry")
	}
	// Back and gone again is a second stop.
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = NULL WHERE id = 'mia'`)
	wantShown(t, "back", shown, true, false)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = '2030-01-01T00:00:00Z' WHERE id = 'mia'`)
	wantShown(t, "gone again", shown, false, false)
	if n := ruleInboxNotices(t, rig.h); n != 2 {
		t.Fatalf("notices for two stops = %d, want 2", n)
	}
}

func TestPublicRights_AgentMarkWaitsForAPerson(t *testing.T) {
	h, wsID, crewID, agentID := pageInternalSaveFixture(t)
	pagesExec(t, h, `UPDATE crews SET autonomy_level = 'full' WHERE id = ?`, crewID)
	body := `{"workspace_id":"` + wsID + `","crew_id":"` + crewID + `","agent_id":"` + agentID + `","name":"Board",
		"panels":[{"id":"p1","schema":"status.v1","owner":"crew/eng-pages","producer":"agent/lead-pages","sla_seconds":30,"public":true}]}`
	ruleWantCode(t, "agent save", newRecorderFor(h.InternalSave, hostCall(httptest.NewRequest("POST", "/api/v1/internal/pages/save", strings.NewReader(body)))), http.StatusCreated)
	var pageID string
	if err := h.db.QueryRow(`SELECT id FROM pages`).Scan(&pageID); err != nil {
		t.Fatal(err)
	}
	if ids, err := h.publicPanelIDs(t.Context(), pageID); err != nil || len(ids) != 0 {
		t.Fatalf("an agent's mark is published: %v, %v", ids, err)
	}
}

func newRecorderFor(handler http.HandlerFunc, r *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	handler(rr, r)
	return rr
}
