package api

// A token's scopes, a moved rule and a reused crew slug
// (pages_rule_rights.go, docs/specs/pages.md §7.1d).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pages"
)

// withToken makes the request one of a CLI token limited to scopes.
func withToken(r *http.Request, scopes ...string) *http.Request {
	set := stringSet{}
	for _, scope := range scopes {
		set[scope] = struct{}{}
	}
	return r.WithContext(context.WithValue(r.Context(), ctxTokenScopes, set))
}

func rulePatchWithToken(t *testing.T, rig *pageRefreshRig, body string, scopes ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := pagesHumanRequest(t, "PATCH", "/api/v1/pages/flotila", rig.wsID, "mia", "MANAGER", body)
	req.SetPathValue("slug", "flotila")
	return newRecorderFor(rig.h.Update, withToken(req, scopes...))
}

// ruleScopeRefused is a 403 that names the scope.
func ruleScopeRefused(t *testing.T, what string, rr *httptest.ResponseRecorder, scope string) {
	t.Helper()
	ruleWantCode(t, what, rr, http.StatusForbidden)
	if !strings.Contains(rr.Body.String(), "needs the scope "+scope) {
		t.Fatalf("%s: the refusal does not name %s: %s", what, scope, rr.Body)
	}
}

var ruleScopeCases = map[string]struct{ sensor, report, scope, other string }{
	pageRuleWake:      {ruleWake, "", "crews:write", "workspace:admin"},
	pageRuleOnFailure: {ruleLapse, "", "crews:write", "workspace:admin"},
	pageRuleRefresh:   {"", ruleRefresh, "workspace:admin", "crews:write"},
	pageRulePublic:    {`,"public":true`, "", "workspace:admin", "crews:write"},
}

func TestPageRuleScope_AddChangeAndAllow(t *testing.T) {
	for kind, tc := range ruleScopeCases {
		t.Run(kind, func(t *testing.T) {
			with := `{"panels":` + rulePanels(tc.sensor, tc.report) + `}`
			changed := strings.NewReplacer("script/watch.sh", "script/other.sh", "routine/incident-rozbor", "routine/payroll").Replace(with)

			rig := newRuleRig(t, rulePanels("", ""))
			ruleScopeRefused(t, "add", rulePatchWithToken(t, rig, with, "agents:write", tc.other), tc.scope)
			ruleScopeRefused(t, "add with no scope", rulePatchWithToken(t, rig, with), tc.scope)
			ruleWantCode(t, "unrelated edit", rulePatchWithToken(t, rig, `{"name":"Renamed"}`, "agents:write"), http.StatusOK)
			ruleWantCode(t, "add with the scope", rulePatchWithToken(t, rig, with, tc.scope), http.StatusOK)
			ruleScopeRefused(t, "change", rulePatchWithToken(t, rig, changed, "agents:write", tc.other), tc.scope)
			ruleWantCode(t, "same rules", rulePatchWithToken(t, rig, with, "agents:write"), http.StatusOK)
			if got := ruleAuthors(t, rig.h); got != kind+"=mia" {
				t.Fatalf("authors = %s", got)
			}

			pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL`)
			read := pagesHumanRequest(t, "GET", "/api/v1/pages/flotila", rig.wsID, "mia", "MANAGER", "")
			read.SetPathValue("slug", "flotila")
			held := rulesOnHoldIn(t, "read", newRecorderFor(rig.h.Get, withToken(read, "agents:write", tc.other)))
			if len(held) != 1 || held[0].CanApprove || !strings.Contains(held[0].WhoCanApprove, tc.scope) {
				t.Fatalf("a limited token is told %+v", held)
			}
			ruleScopeRefused(t, "allow", rulePatchWithToken(t, rig, ruleApproval(held...), "agents:write", tc.other), tc.scope)
			if got := ruleAuthors(t, rig.h); got != kind+"=nobody" {
				t.Fatalf("a refused approval turned the rule on: %s", got)
			}
			ruleWantCode(t, "allow with the scope", rulePatchWithToken(t, rig, ruleApproval(held...), tc.scope), http.StatusOK)
			if got := ruleAuthors(t, rig.h); got != kind+"=mia" {
				t.Fatalf("authors = %s", got)
			}
		})
	}
}

func TestPageRuleScope_CreateAndRollback(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, "")) // version 1
	create := func(slug string, scopes ...string) *httptest.ResponseRecorder {
		req := pagesHumanRequest(t, "POST", "/api/v1/pages", rig.wsID, "mia", "MANAGER", `{"slug":"`+slug+`","name":"New","panels":`+rulePanels(ruleWake, "")+`}`)
		return newRecorderFor(rig.h.Create, withToken(req, scopes...))
	}
	ruleScopeRefused(t, "create", create("one", "workspace:admin"), "crews:write")
	ruleWantCode(t, "create with the scope", create("two", "workspace:admin", "crews:write"), http.StatusCreated)

	// What a rollback brings back is on hold whatever the token.
	ruleWantCode(t, "remove", rulePatchWithToken(t, rig, `{"panels":`+rulePanels("", "")+`}`, "agents:write"), http.StatusOK)
	for _, scope := range []string{"agents:write", "*"} {
		req := pagesHumanRequest(t, "POST", "/api/v1/pages/flotila/rollback", rig.wsID, "mia", "MANAGER", `{"to":1}`)
		req.SetPathValue("slug", "flotila")
		ruleWantCode(t, "rollback", newRecorderFor(rig.h.Rollback, withToken(req, scope)), http.StatusOK)
		rig.checkWake(t)
	}
}

// The scope counts for the person who wrote the rule into the draft and for the
// one who publishes it.
func TestPageRuleScope_Publish(t *testing.T) {
	const full, limited = "crews:write", "agents:write"
	for name, tc := range map[string]struct {
		author, publisher string
		named             bool
		code              int
		want              string
	}{
		"both have it":                   {full, full, false, http.StatusOK, "owner"},
		"the author's token lacks it":    {limited, full, false, http.StatusOK, "nobody"},
		"the publisher's token lacks it": {full, limited, false, http.StatusOK, "nobody"},
		"named":                          {limited, full, true, http.StatusOK, "owner"},
		"named without it":               {limited, limited, true, http.StatusForbidden, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, ws, user := reviewFixture(t)
			ruleWantCode(t, "draft", projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()), http.StatusOK)
			var doc pages.Document
			if err := json.Unmarshal([]byte(reviewDraftWithRoutines(t, h, "health")), &doc); err != nil {
				t.Fatal(err)
			}
			doc.Spec.Panels[0].OnFailure = &pages.PanelOnFailure{Issue: "crew/lookout"}
			body, _ := json.Marshal(map[string]any{"expected_revision": 1, "project": projectTestSource(), "definition": doc})
			put := pagesRequest(t, "PUT", "/", ws, user, "OWNER", string(body))
			put.SetPathValue("slug", "health")
			ruleWantCode(t, "write the rule", newRecorderFor(h.PutProject, withToken(put, tc.author)), http.StatusOK)

			zero := int64(0)
			publish := pageProjectPublishRequest{BuildID: reviewBuildRevision(t, h, ws, user, 2), ExpectedRevision: 2, ExpectedPublication: &zero,
				ReviewedCode: true, ExpectedDefinitionDigest: reviewLiveDigest(t, h, "health"), ExpectedRoutineDigests: map[string]string{}}
			if tc.named {
				publish.ApproveRules = ruleApprovals(ruleReviewAs(t, h, ws, user, "OWNER")...)
				if len(publish.ApproveRules) != 1 {
					t.Fatalf("the review lists %+v", publish.ApproveRules)
				}
			}
			body, _ = json.Marshal(publish)
			post := pagesRequest(t, "POST", "/", ws, user, "OWNER", string(body))
			post.SetPathValue("slug", "health")
			ruleWantCode(t, "publish", newRecorderFor(h.PublishProject, withToken(post, tc.publisher)), tc.code)
			want := map[string]string{"owner": "on_failure=" + user, "nobody": "on_failure=nobody", "": ""}[tc.want]
			if got := ruleAuthors(t, h); got != want {
				t.Fatalf("authors = %q, want %q", got, want)
			}
		})
	}
}

// A rule on hold is still on hold on a panel with another id.
func TestPageRuleApproval_AMovedRuleStaysOnHold(t *testing.T) {
	const renamed = `"id":"sluzby-2"`
	rename := func(panels string) string { return strings.Replace(panels, `"id":"sluzby"`, renamed, 1) }
	retarget := func(panels string) string { return strings.Replace(panels, "crew/devops", "crew/finance", 1) }
	beside := func(sensor, moved string) string {
		return `[{` + ruleSensor + sensor + `},{` + strings.Replace(ruleSensor, `"id":"sluzby"`, renamed, 1) + moved + `}]`
	}
	held := rulePanels(ruleWake, "")
	for name, tc := range map[string]struct {
		acts   bool
		panels string
		want   string
	}{
		"panel renamed":                        {false, rename(held), "wake=nobody"},
		"panel renamed, rule changed":          {false, rename(retarget(held)), "wake=nobody"},
		"moved to a new panel":                 {false, beside("", ruleWake), "wake=nobody"},
		"copied to a new panel":                {false, beside(ruleWake, ruleWake), "wake=nobody,wake=nobody"},
		"another rule on another panel":        {false, beside(ruleWake, retarget(ruleWake)), "wake=mia,wake=nobody"},
		"panel renamed, the rule was allowed":  {true, rename(held), "wake=mia"},
		"another kind, the held panel renamed": {false, rename(rulePanels(ruleLapse, "")), "on_failure=mia"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newRuleRig(t, held)
			if !tc.acts {
				pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL`)
			}
			ruleWantCode(t, "save", rulePatchAs(t, rig, "mia", "MANAGER", `{"panels":`+tc.panels+`}`), http.StatusOK)
			var got string
			if err := rig.h.db.QueryRow(`SELECT group_concat(rule) FROM (
				SELECT kind || '=' || COALESCE(set_by_user_id, 'nobody') AS rule FROM page_rule_authors ORDER BY rule)`).Scan(&got); err != nil || got != tc.want {
				t.Fatalf("authors = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

// The same between the revisions of a project draft.
func TestPageRuleApproval_AMovedDraftRuleStaysOnHold(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, ""))
	var pageID, with string
	if err := rig.h.db.QueryRow(`SELECT id, spec_json FROM pages WHERE slug = 'flotila'`).Scan(&pageID, &with); err != nil {
		t.Fatal(err)
	}
	without := strings.Replace(with, `"wake"`, `"x-wake"`, 1)
	moved := strings.Replace(with, `"id":"sluzby"`, `"id":"sluzby-2"`, 1)
	changed := strings.Replace(moved, "crew/devops", "crew/finance", 1)
	if moved == with || changed == moved {
		t.Fatalf("setup: %s", with)
	}
	for name, tc := range map[string]struct{ writer, last, want string }{
		"an agent's rule, panel renamed":                 {"", moved, ""},
		"an agent's rule, panel renamed and changed":     {"", changed, ""},
		"their own rule, panel renamed and rule changed": {"mia", changed, "mia"},
	} {
		t.Run(name, func(t *testing.T) {
			pagesExec(t, rig.h, `DELETE FROM page_project_revisions`)
			for i, r := range [][2]string{{"bob", without}, {tc.writer, with}, {"mia", tc.last}} {
				pagesExec(t, rig.h, `INSERT INTO page_project_revisions (page_id, revision, source_digest, actor_user_id, created_at, spec_json)
					VALUES (?, ?, ?, NULLIF(?, ''), '2026-01-01T00:00:00Z', ?)`, pageID, i+1, strings.Repeat("a", 64), r[0], r[1])
			}
			authors, err := rig.h.draftRuleAuthors(t.Context(), rig.wsID, &pageRecord{ID: pageID}, 3, nil)
			if err != nil {
				t.Fatal(err)
			}
			asked, err := pageRulesOfSpec(tc.last)
			if err != nil || len(asked) != 1 {
				t.Fatalf("rules %+v, %v", asked, err)
			}
			if got := authors[asked[0].key()].UserID; got != tc.want {
				t.Fatalf("author = %q, want %q", got, tc.want)
			}
		})
	}
}

// A slug given to another crew does not take the rule along.
func TestPageRuleRights_AReusedCrewSlug(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, ""))
	pagesExec(t, rig.h, `UPDATE crews SET slug = 'devops-old' WHERE id = 'crew-devops'`)
	pagesExec(t, rig.h, `UPDATE crews SET slug = 'devops' WHERE id = 'crew-finance'`)
	rig.fireWake(t)
	if d, f := rig.issuesIn(t, "crew-devops"), rig.issuesIn(t, "crew-finance"); d != 0 || f != 0 {
		t.Fatalf("issues = %d and %d, want none", d, f)
	}
	held := rulesOnHoldFor(t, rig, "mia", "MANAGER")
	if len(held) != 1 || !strings.Contains(held[0].Reason, "crew/devops is not the crew it was set for") {
		t.Fatalf("on hold: %+v", held)
	}
	ruleWantCode(t, "allow", rulePatchAs(t, rig, "mia", "MANAGER", ruleApproval(held...)), http.StatusOK)
	rig.fireWake(t)
	if n := rig.issuesIn(t, "crew-finance"); n != 1 {
		t.Fatalf("issues after the approval = %d, want 1", n)
	}
}

// Who sees a public panel depends on the crew its row names, not on the slug.
func TestPublicRights_RenamingTheCrewKeepsThePanel(t *testing.T) {
	rig, shown := newPublicRightsRig(t, "MEMBER")
	publicPatchAs(t, rig, "mia", "MANAGER", publicPanelsBody("uzaverka", publicMarkInternal, `"public": true, `+publicMarkInternal), http.StatusOK)
	wantShown(t, "before", shown, true, true)
	pagesExec(t, rig.h, `UPDATE crews SET slug = 'watch' WHERE id = 'crew-lookout'`)
	wantShown(t, "after the rename", shown, true, true)
	pagesExec(t, rig.h, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-new', ?, 'New', 'lookout')`, rig.wsID)
	wantShown(t, "after another crew took the slug", shown, true, true)
}

func TestPageRuleApproval_TheEffectNamesTheAnswerPanel(t *testing.T) {
	rig := newRuleRig(t, rulePanels(strings.Replace(ruleWake, `"agent":`, `"writes":"incident","agent":`, 1), ""))
	pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL`)
	held := rulesOnHoldFor(t, rig, "mia", "MANAGER")
	if len(held) != 1 || !strings.Contains(held[0].Effect, `write its answer to panel "incident"`) {
		t.Fatalf("on hold: %+v", held)
	}
}

// A list that cannot be read is not an empty list, and the page still opens.
func TestPageRuleApproval_TheListIsUnavailable(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, ""))
	pagesExec(t, rig.h, `ALTER TABLE page_rule_authors RENAME TO page_rule_authors_away`)
	rr := ruleGetAs(t, rig, "mia", "MANAGER")
	ruleWantCode(t, "read", rr, http.StatusOK)
	if !strings.Contains(rr.Body.String(), `"rules_on_hold_unavailable":true`) {
		t.Fatalf("the answer does not say so: %s", rr.Body)
	}
}
