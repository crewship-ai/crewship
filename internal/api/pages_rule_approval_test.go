package api

// Approving a rule on hold (pages_rule_approval.go, docs/specs/pages.md §7.1d).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pages"
)

func rulesOnHoldIn(t *testing.T, what string, rr *httptest.ResponseRecorder) []pageRuleOnHoldWire {
	t.Helper()
	ruleWantCode(t, what, rr, http.StatusOK)
	var out struct {
		Held []pageRuleOnHoldWire `json:"rules_on_hold"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Held
}

func ruleGetSlugAs(t *testing.T, rig *pageRefreshRig, slug, user, role string) *httptest.ResponseRecorder {
	t.Helper()
	req := pagesHumanRequest(t, "GET", "/api/v1/pages/"+slug, rig.wsID, user, role, "")
	req.SetPathValue("slug", slug)
	return newRecorderFor(rig.h.Get, req)
}

func ruleGetAs(t *testing.T, rig *pageRefreshRig, user, role string) *httptest.ResponseRecorder {
	t.Helper()
	return ruleGetSlugAs(t, rig, "flotila", user, role)
}

func rulesOnHoldFor(t *testing.T, rig *pageRefreshRig, user, role string) []pageRuleOnHoldWire {
	t.Helper()
	return rulesOnHoldIn(t, "read", ruleGetAs(t, rig, user, role))
}

func ruleApprovals(held ...pageRuleOnHoldWire) []pageRuleApproval {
	out := []pageRuleApproval{}
	for _, r := range held {
		out = append(out, pageRuleApproval{Panel: r.Panel, Rule: r.Rule, Hash: r.Hash})
	}
	return out
}

func ruleApproval(held ...pageRuleOnHoldWire) string {
	raw, _ := json.Marshal(map[string]any{"approve_rules": ruleApprovals(held...)})
	return string(raw)
}

func ruleAuthors(t *testing.T, h *PageHandler) string {
	t.Helper()
	var got string
	if err := h.db.QueryRow(`SELECT COALESCE(group_concat(kind || '=' || who), '') FROM (
		SELECT kind, COALESCE(set_by_user_id, 'agent:' || set_by_agent_id, 'nobody') AS who FROM page_rule_authors ORDER BY kind)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

// ruleHeldRig has a wake and a refresh rule nobody stands behind.
func ruleHeldRig(t *testing.T) (*pageRefreshRig, string) {
	t.Helper()
	panels := rulePanels(ruleWake, ruleRefresh)
	rig := newRuleRig(t, panels)
	pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL`)
	return rig, panels
}

func TestPageRuleApproval_OnlyTheNamedRuleTurnsOn(t *testing.T) {
	rig, panels := ruleHeldRig(t)
	titled := `{"panels":` + strings.Replace(panels, `"id":"sluzby"`, `"id":"sluzby","title":"Services"`, 1)
	for name, body := range map[string]string{"panel title": titled + `}`, "the same panels": titled + `}`, "rename": `{"name":"Other"}`} {
		rr := rulePatchAs(t, rig, "mia", "MANAGER", body)
		if held := rulesOnHoldIn(t, name, rr); len(held) != 2 {
			t.Fatalf("%s: the answer lists %d rules on hold, want 2: %s", name, len(held), rr.Body)
		}
	}
	if got := ruleAuthors(t, rig.h); got != "refresh=nobody,wake=nobody" {
		t.Fatalf("an ordinary save approved a rule: %s", got)
	}
	rig.checkWake(t)

	versions := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM page_versions`)
	var wake pageRuleOnHoldWire
	for _, r := range rulesOnHoldFor(t, rig, "mia", "MANAGER") {
		if r.Rule == pageRuleWake {
			wake = r
		}
	}
	if wake.PanelTitle != "Services" || !wake.CanApprove || !strings.Contains(wake.Effect, `Creates an issue for crew/devops when this is true: any(state == "critical")`) {
		t.Fatalf("the rule is described as %+v", wake)
	}
	held := rulesOnHoldIn(t, "allow", rulePatchAs(t, rig, "mia", "MANAGER", ruleApproval(wake)))
	if len(held) != 1 || held[0].Rule != pageRuleRefresh {
		t.Fatalf("still on hold: %+v, want the refresh rule", held)
	}
	if got := ruleAuthors(t, rig.h); got != "refresh=nobody,wake=mia" {
		t.Fatalf("authors = %s", got)
	}
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM page_versions`); n != versions {
		t.Fatalf("an approval alone saved a version: %d, was %d", n, versions)
	}
	var by, metadata string
	if err := rig.h.db.QueryRow(`SELECT user_id, metadata FROM audit_logs WHERE action = 'page.rule_approved'`).Scan(&by, &metadata); err != nil ||
		by != "mia" || !strings.Contains(metadata, `"panel":"sluzby"`) || !strings.Contains(metadata, wake.Hash) {
		t.Fatalf("audit: %v, by %q, %s", err, by, metadata)
	}
	rig.fireWake(t)
	if n := rig.issuesIn(t, "crew-devops"); n != 1 {
		t.Fatalf("issues = %d, want 1", n)
	}
	// Naming a rule that acts already changes nothing.
	ruleWantCode(t, "allow again", rulePatchAs(t, rig, rig.userID, "OWNER", ruleApproval(wake)), http.StatusOK)
	if got := ruleAuthors(t, rig.h); got != "refresh=nobody,wake=mia" {
		t.Fatalf("authors after a second approval = %s", got)
	}

	// Stopping again after an approval is news again, once.
	before := ruleInboxNotices(t, rig.h)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = 'mia'`)
	rig.checkWake(t)
	rig.checkWake(t)
	if n := ruleInboxNotices(t, rig.h) - before; n == 0 {
		t.Fatal("the second stop was not reported")
	}
}

func TestPageRuleApproval_NeedsTheRight(t *testing.T) {
	rig, panels := ruleHeldRig(t)
	held := rulesOnHoldFor(t, rig, "bob", "VIEWER")
	if len(held) != 2 || held[0].CanApprove || !strings.Contains(held[0].WhoCanApprove, "workspace admin") {
		t.Fatalf("a viewer sees %+v", held)
	}
	for _, r := range held {
		body := `{"name":"Not saved","panels":` + panels + `,` + strings.TrimPrefix(ruleApproval(r), "{")
		rr := rulePatchAs(t, rig, "bob", "VIEWER", body)
		ruleWantCode(t, r.Rule, rr, http.StatusForbidden)
		if !strings.Contains(rr.Body.String(), "It can be allowed by someone who can edit this page") {
			t.Fatalf("the refusal does not say who can: %s", rr.Body)
		}
	}
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM pages WHERE name = 'Not saved'`); n != 0 || ruleAuthors(t, rig.h) != "refresh=nobody,wake=nobody" {
		t.Fatal("a refused approval changed the page")
	}
	// Somebody who set the rule and lost the right cannot renew it either.
	pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = 'bob'`)
	ruleWantCode(t, "own rule", rulePatchAs(t, rig, "bob", "VIEWER", ruleApproval(held...)), http.StatusForbidden)
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM audit_logs WHERE action = 'page.rule_approved'`); n != 0 {
		t.Fatal("a refused approval is in the audit log")
	}
}

func TestPageRuleApproval_AChangedRuleConflicts(t *testing.T) {
	rig, panels := ruleHeldRig(t)
	seen := rulesOnHoldFor(t, rig, "mia", "MANAGER")
	// The rule changes after it was shown, and stays on hold.
	changed := strings.Replace(panels, `"agent":"crew/devops"`, `"agent":"crew/finance"`, 1)
	ruleWantCode(t, "change", rulePatchAs(t, rig, rig.userID, "OWNER", `{"panels":`+changed+`}`), http.StatusOK)
	for name, body := range map[string]string{
		"stale":         ruleApproval(seen...),
		"another panel": `{"approve_rules":[{"panel":"incident","rule":"wake","hash":"` + seen[0].Hash + `"}]}`,
		"no hash":       `{"approve_rules":[{"panel":"sluzby","rule":"wake"}]}`,
	} {
		rr := rulePatchAs(t, rig, "mia", "MANAGER", body)
		ruleWantCode(t, name, rr, http.StatusConflict)
		if !strings.Contains(rr.Body.String(), "Open the page again") {
			t.Fatalf("%s: %s", name, rr.Body)
		}
	}
	if got := ruleAuthors(t, rig.h); got != "refresh=nobody,wake=nobody" {
		t.Fatalf("a stale approval turned a rule on: %s", got)
	}
}

// Editing a rule on hold, whatever part of it, leaves it on hold with its new
// content. Only an approval that names that content turns it on.
func TestPageRuleApproval_AnEditStaysOnHold(t *testing.T) {
	const failure = `,"on_failure":{"issue":"crew/devops"}`
	setup := func(t *testing.T, rule string) (*pageRefreshRig, string) {
		panels := rulePanels(rule, "")
		rig := newRuleRig(t, panels)
		pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL`)
		return rig, panels
	}
	for name, tc := range map[string]struct{ rule, from, to string }{
		"wake producer":       {ruleWake, `"producer":"script/watch.sh"`, `"producer":"script/other.sh"`},
		"wake target":         {ruleWake, `"agent":"crew/devops"`, `"agent":"crew/finance"`},
		"on_failure producer": {failure, `"producer":"script/watch.sh"`, `"producer":"script/other.sh"`},
		"public producer":     {`,"public":true`, `"producer":"script/watch.sh"`, `"producer":"script/other.sh"`},
		"on_failure SLA":      {failure, `"sla_seconds":300`, `"sla_seconds":600`},
		"on_failure target":   {failure, `"issue":"crew/devops"`, `"issue":"crew/finance"`},
	} {
		t.Run(name, func(t *testing.T) {
			rig, panels := setup(t, tc.rule)
			seen := rulesOnHoldFor(t, rig, "mia", "MANAGER")
			edited := strings.Replace(panels, tc.from, tc.to, 1)
			if edited == panels || len(seen) != 1 {
				t.Fatalf("setup: %d on hold, panels %s", len(seen), panels)
			}
			save := `{"panels":` + edited
			withOld := save + `,` + strings.TrimPrefix(ruleApproval(seen...), "{")
			ruleWantCode(t, "edit with the old hash", rulePatchAs(t, rig, "mia", "MANAGER", withOld), http.StatusConflict)
			held := rulesOnHoldIn(t, "edit", rulePatchAs(t, rig, "mia", "MANAGER", save+`}`))
			if len(held) != 1 || held[0].Hash == seen[0].Hash {
				t.Fatalf("after the edit: %+v, before %+v", held, seen)
			}
			if got := ruleAuthors(t, rig.h); got != seen[0].Rule+"=nobody" {
				t.Fatalf("the edit turned the rule on: %s", got)
			}

			// The same edit from the start, allowed in the save that makes it.
			ruleWantCode(t, "back", rulePatchAs(t, rig, "mia", "MANAGER", `{"panels":`+panels+`}`), http.StatusOK)
			withNew := save + `,` + strings.TrimPrefix(ruleApproval(held...), "{")
			if left := rulesOnHoldIn(t, "edit and allow", rulePatchAs(t, rig, "mia", "MANAGER", withNew)); len(left) != 0 {
				t.Fatalf("still on hold: %+v", left)
			}
			if got := ruleAuthors(t, rig.h); got != seen[0].Rule+"=mia" {
				t.Fatalf("authors = %s", got)
			}
			if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM audit_logs WHERE action = 'page.rule_approved' AND user_id = 'mia'`); n != 1 {
				t.Fatalf("approvals in the audit log = %d, want 1", n)
			}
		})
	}
	t.Run("removed in one save, added in a later one", func(t *testing.T) {
		rig, panels := setup(t, ruleWake)
		ruleWantCode(t, "remove", rulePatchAs(t, rig, "mia", "MANAGER", `{"panels":`+rulePanels("", "")+`}`), http.StatusOK)
		ruleWantCode(t, "add", rulePatchAs(t, rig, "mia", "MANAGER", `{"panels":`+panels+`}`), http.StatusOK)
		if got := ruleAuthors(t, rig.h); got != "wake=mia" {
			t.Fatalf("authors = %s", got)
		}
	})
	t.Run("an edit of a rule that acts", func(t *testing.T) {
		panels := rulePanels(ruleWake, "")
		rig := newRuleRig(t, panels)
		ruleWantCode(t, "edit", rulePatchAs(t, rig, "mia", "MANAGER",
			`{"panels":`+strings.Replace(panels, `"agent":"crew/devops"`, `"agent":"crew/finance"`, 1)+`}`), http.StatusOK)
		if got := ruleAuthors(t, rig.h); got != "wake=mia" {
			t.Fatalf("authors = %s", got)
		}
	})
	t.Run("without the right", func(t *testing.T) {
		rig, panels := setup(t, ruleWake)
		ruleWantCode(t, "edit", rulePatchAs(t, rig, "bob", "VIEWER",
			`{"panels":`+strings.Replace(panels, `"agent":"crew/devops"`, `"agent":"crew/finance"`, 1)+`}`), http.StatusForbidden)
	})
}

// The list and the approval are for people who may edit the page, about panels
// they may see.
func TestPageRuleApproval_WhoSeesTheList(t *testing.T) {
	rig, _ := ruleHeldRig(t)
	seen := rulesOnHoldFor(t, rig, "mia", "MANAGER")
	// A reader: reaches the page through the crew that owns its panels.
	pagesExec(t, rig.h, `UPDATE pages SET owner_crew_id = NULL, owner_user_id = 'mia' WHERE slug = 'flotila'`)
	if rr := ruleGetAs(t, rig, "bob", "VIEWER"); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "on_hold") {
		t.Fatalf("a reader is told about rules on hold: %d %s", rr.Code, rr.Body)
	}
	// An editor outside that crew.
	pagesExec(t, rig.h, `DELETE FROM crew_members WHERE user_id = 'mia'`)
	pagesExec(t, rig.h, `UPDATE workspace_members SET role = 'MEMBER', capabilities = '["chat","issue.create","routine.run"]' WHERE user_id = 'mia'`)
	InvalidateCapabilityCache(rig.wsID, "mia")
	if rr := ruleGetAs(t, rig, "mia", "MEMBER"); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "on_hold") {
		t.Fatalf("an editor is told about a panel they may not see: %d %s", rr.Code, rr.Body)
	}
	ruleWantCode(t, "approve unseen", rulePatchAs(t, rig, "mia", "MEMBER", ruleApproval(seen...)), http.StatusConflict)
}

func TestPageRuleApproval_CreateHasNothingToApprove(t *testing.T) {
	rig := newRuleRig(t, rulePanels("", ""))
	req := pagesHumanRequest(t, "POST", "/api/v1/pages", rig.wsID, rig.userID, "OWNER",
		`{"slug":"new","name":"New","panels":`+rulePanels(ruleWake, "")+`,"approve_rules":[]}`)
	ruleWantCode(t, "create", newRecorderFor(rig.h.Create, req), http.StatusBadRequest)
}

// ruleDraftRig is a page with a built draft whose second revision adds
// on_failure, as an agent leaves it.
func ruleDraftRig(t *testing.T) (h *PageHandler, ws, user string, publish pageProjectPublishRequest) {
	t.Helper()
	h, _, ws, user = reviewFixture(t)
	pagesMember(t, h, ws, "bob", "MEMBER")
	pagesExec(t, h, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-bob', 'crew-lookout', 'bob')`)
	pagesExec(t, h, `UPDATE pages SET owner_user_id = 'bob' WHERE slug = 'health'`)
	pagesExec(t, h, `INSERT INTO page_grants (page_id, subject_type, subject_id, level, granted_by_user_id) SELECT id, 'user', ?, 'write', ? FROM pages WHERE slug = 'health'`, user, user)
	ruleWantCode(t, "draft", projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()), http.StatusOK)
	var doc pages.Document
	if err := json.Unmarshal([]byte(reviewDraftWithRoutines(t, h, "health")), &doc); err != nil {
		t.Fatal(err)
	}
	doc.Spec.Panels[0].OnFailure = &pages.PanelOnFailure{Issue: "crew/lookout"}
	definition, _ := json.Marshal(doc)
	reviewSaveDefinition(t, h, ws, user, "health", 1, projectTestSource(), string(definition))
	pagesExec(t, h, `UPDATE page_project_revisions SET actor_user_id = NULL, actor_json = '{"agent_id":"a"}' WHERE revision = 2`)
	zero := int64(0)
	return h, ws, user, pageProjectPublishRequest{BuildID: reviewBuildRevision(t, h, ws, user, 2), ExpectedRevision: 2, ExpectedPublication: &zero, ReviewedCode: true}
}

func ruleReviewAs(t *testing.T, h *PageHandler, ws, user, role string) []pageRuleOnHoldWire {
	t.Helper()
	req := pagesHumanRequest(t, "GET", "/api/v1/pages/health/project/review", ws, user, role, "")
	req.SetPathValue("slug", "health")
	return rulesOnHoldIn(t, "review", newRecorderFor(h.ReviewProject, req))
}

func TestPageRuleApproval_Publish(t *testing.T) {
	t.Run("on hold unless named", func(t *testing.T) {
		h, ws, user, publish := ruleDraftRig(t)
		if held := ruleReviewAs(t, h, ws, user, "OWNER"); len(held) != 1 || held[0].Rule != pageRuleOnFailure || !held[0].CanApprove {
			t.Fatalf("the review lists %+v", held)
		}
		rr := publishCall(t, h, ws, user, "OWNER", "health", publish)
		if held := rulesOnHoldIn(t, "publish", rr); len(held) != 1 {
			t.Fatalf("the receipt lists %+v", held)
		}
		if got := ruleAuthors(t, h); got != "on_failure=nobody" {
			t.Fatalf("authors = %s", got)
		}
		if n := ruleInboxNotices(t, h); n == 0 {
			t.Fatal("nobody was told")
		}
	})
	t.Run("named", func(t *testing.T) {
		h, ws, user, publish := ruleDraftRig(t)
		publish.ApproveRules = ruleApprovals(ruleReviewAs(t, h, ws, user, "OWNER")...)
		if held := rulesOnHoldIn(t, "publish", publishCall(t, h, ws, user, "OWNER", "health", publish)); len(held) != 0 {
			t.Fatalf("the receipt lists %+v", held)
		}
		if got := ruleAuthors(t, h); got != "on_failure="+user {
			t.Fatalf("authors = %s", got)
		}
		if n := pagesCountIn(t, h, `SELECT COUNT(*) FROM audit_logs WHERE action = 'page.rule_approved' AND user_id = ?`, user); n != 1 {
			t.Fatalf("audit entries = %d, want 1", n)
		}
	})
	t.Run("changed in the draft by a person", func(t *testing.T) {
		h, ws, user, publish := ruleDraftRig(t)
		var definition string
		if err := h.db.QueryRow(`SELECT spec_json FROM page_project_revisions WHERE revision = 2`).Scan(&definition); err != nil {
			t.Fatal(err)
		}
		var doc pages.Document
		if err := json.Unmarshal([]byte(definition), &doc); err != nil {
			t.Fatal(err)
		}
		doc.Spec.Panels[0].SLA = "77m"
		edited, _ := json.Marshal(doc)
		seen := ruleReviewAs(t, h, ws, user, "OWNER")
		reviewSaveDefinition(t, h, ws, user, "health", 2, projectTestSource(), string(edited))
		publish.BuildID, publish.ExpectedRevision = reviewBuildRevision(t, h, ws, user, 3), 3
		held := ruleReviewAs(t, h, ws, user, "OWNER")
		if len(held) != 1 || held[0].Hash == seen[0].Hash {
			t.Fatalf("the review lists %+v, before %+v", held, seen)
		}
		publish.ApproveRules = ruleApprovals(seen...)
		ruleWantCode(t, "old hash", publishCall(t, h, ws, user, "OWNER", "health", publish), http.StatusConflict)
		publish.ApproveRules = nil
		if held := rulesOnHoldIn(t, "publish", publishCall(t, h, ws, user, "OWNER", "health", publish)); len(held) != 1 {
			t.Fatalf("the receipt lists %+v", held)
		}
		if got := ruleAuthors(t, h); got != "on_failure=nobody" {
			t.Fatalf("authors = %s", got)
		}
	})
	t.Run("without the right, and stale", func(t *testing.T) {
		h, ws, _, publish := ruleDraftRig(t)
		held := ruleReviewAs(t, h, ws, "bob", "MEMBER")
		if len(held) != 1 || held[0].CanApprove {
			t.Fatalf("the owner's review lists %+v", held)
		}
		publish.ApproveRules = ruleApprovals(held...)
		ruleWantCode(t, "named", publishCall(t, h, ws, "bob", "MEMBER", "health", publish), http.StatusForbidden)
		publish.ApproveRules[0].Hash = "other"
		rr := publishCall(t, h, ws, "bob", "MEMBER", "health", publish)
		ruleWantCode(t, "stale", rr, http.StatusConflict)
		if !strings.Contains(rr.Body.String(), `"conflict":"definition"`) {
			t.Fatalf("the conflict has no kind: %s", rr.Body)
		}
		if n := pagesCountIn(t, h, `SELECT COUNT(*) FROM page_project_publications`); n != 0 {
			t.Fatal("a refused publication went live")
		}
		publish.ApproveRules = nil
		ruleWantCode(t, "not named", publishCall(t, h, ws, "bob", "MEMBER", "health", publish), http.StatusOK)
		if got := ruleAuthors(t, h); got != "on_failure=nobody" {
			t.Fatalf("authors = %s", got)
		}
	})
}

// Who wrote a rule into a draft counts only when a person did, every time.
func TestPageRuleApproval_DraftAuthors(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, ""))
	var pageID, with string
	if err := rig.h.db.QueryRow(`SELECT id, spec_json FROM pages WHERE slug = 'flotila'`).Scan(&pageID, &with); err != nil {
		t.Fatal(err)
	}
	without := strings.Replace(with, `"wake"`, `"x-wake"`, 1)
	other := strings.Replace(with, "crew/devops", "crew/finance", 1)
	type revision struct {
		n        int
		by, spec string
	}
	for name, tc := range map[string]struct {
		revisions []revision
		// live: the live page has the rule and it acts; edited: whose rule is asked about.
		live, edited bool
		want         string
	}{
		"a person adds it, an agent saves later": {[]revision{{1, "bob", without}, {2, "mia", with}, {3, "", with}}, false, false, "mia"},
		"an agent adds it, a person saves later": {[]revision{{1, "bob", without}, {2, "", with}, {3, "mia", with}}, false, false, ""},
		"copied in with the first draft":         {[]revision{{1, "mia", with}, {2, "mia", with}}, false, false, ""},
		"a person restores an agent's rule":      {[]revision{{1, "bob", without}, {2, "", with}, {3, "mia", without}, {4, "mia", with}}, false, false, ""},
		"an agent restores a person's rule":      {[]revision{{1, "bob", without}, {2, "mia", with}, {3, "mia", without}, {4, "", with}}, false, false, ""},
		"the revision before it was trimmed":     {[]revision{{3, "bob", without}, {5, "mia", with}}, false, false, ""},
		"somebody without the right adds it":     {[]revision{{1, "mia", without}, {2, "bob", with}}, false, false, ""},
		"a person changes an agent's rule":       {[]revision{{1, "bob", without}, {2, "", with}, {3, "mia", other}}, false, true, ""},
		"a person changes a rule without right":  {[]revision{{1, "mia", without}, {2, "bob", with}, {3, "mia", other}}, false, true, ""},
		"a person changes their own rule":        {[]revision{{1, "bob", without}, {2, "mia", with}, {3, "mia", other}}, false, true, "mia"},
		"a person changes a live rule that acts": {[]revision{{1, "mia", with}, {2, "mia", other}}, true, true, "mia"},
		"a person changes a live rule on hold":   {[]revision{{1, "mia", with}, {2, "mia", other}}, false, true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			pagesExec(t, rig.h, `DELETE FROM page_project_revisions`)
			for _, r := range tc.revisions {
				pagesExec(t, rig.h, `INSERT INTO page_project_revisions (page_id, revision, source_digest, actor_user_id, created_at, spec_json)
					VALUES (?, ?, ?, NULLIF(?, ''), '2026-01-01T00:00:00Z', ?)`, pageID, r.n, strings.Repeat("a", 64), r.by, r.spec)
			}
			original, _ := pageRulesOfSpec(with)
			asked := original
			if tc.edited {
				asked, _ = pageRulesOfSpec(other)
			}
			rec := &pageRecord{ID: pageID}
			authors, err := rig.h.draftRuleAuthors(context.Background(), rig.wsID, rec, 9, map[pageRuleKey]bool{original[0].key(): tc.live})
			if err != nil {
				t.Fatal(err)
			}
			if got := authors[asked[0].key()].UserID; got != tc.want {
				t.Fatalf("author = %q, want %q", got, tc.want)
			}
		})
	}
}
