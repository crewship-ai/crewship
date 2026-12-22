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
		SELECT kind, COALESCE(set_by_user_id, 'crew:' || set_by_crew_id, 'nobody') AS who FROM page_rule_authors ORDER BY kind)`).Scan(&got); err != nil {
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
	// The rule changes after it was shown, and is on hold again.
	changed := strings.Replace(panels, `"agent":"crew/devops"`, `"agent":"crew/finance"`, 1)
	ruleWantCode(t, "change", rulePatchAs(t, rig, rig.userID, "OWNER", `{"panels":`+changed+`}`), http.StatusOK)
	pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL`)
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
	type revision struct {
		n        int
		by, spec string
	}
	for name, tc := range map[string]struct {
		revisions []revision
		want      string
	}{
		"a person adds it, an agent saves later": {[]revision{{1, "bob", without}, {2, "mia", with}, {3, "", with}}, "mia"},
		"an agent adds it, a person saves later": {[]revision{{1, "bob", without}, {2, "", with}, {3, "mia", with}}, ""},
		"copied in with the first draft":         {[]revision{{1, "mia", with}, {2, "mia", with}}, ""},
		"a person restores an agent's rule":      {[]revision{{1, "bob", without}, {2, "", with}, {3, "mia", without}, {4, "mia", with}}, ""},
		"an agent restores a person's rule":      {[]revision{{1, "bob", without}, {2, "mia", with}, {3, "mia", without}, {4, "", with}}, ""},
		"the revision before it was trimmed":     {[]revision{{3, "bob", without}, {5, "mia", with}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			pagesExec(t, rig.h, `DELETE FROM page_project_revisions`)
			for _, r := range tc.revisions {
				pagesExec(t, rig.h, `INSERT INTO page_project_revisions (page_id, revision, source_digest, actor_user_id, created_at, spec_json)
					VALUES (?, ?, ?, NULLIF(?, ''), '2026-01-01T00:00:00Z', ?)`, pageID, r.n, strings.Repeat("a", 64), r.by, r.spec)
			}
			authors, err := rig.h.draftRuleAuthors(context.Background(), pageID, 9)
			if err != nil {
				t.Fatal(err)
			}
			rules, _ := pageRulesOfSpec(with)
			if got := authors[rules[0].key()].UserID; got != tc.want {
				t.Fatalf("author = %q, want %q", got, tc.want)
			}
		})
	}
}
