package api

// Who may set a panel rule that runs a routine or creates an issue, and for
// whom it keeps acting (pages_rule_rights.go, docs/specs/pages.md §7.1d).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

const (
	ruleSensor  = `"id":"sluzby","schema":"status.v1","owner":"crew/lookout","producer":"script/watch.sh","sla_seconds":300`
	ruleReport  = `"id":"incident","schema":"narrative.v1","owner":"crew/lookout","producer":"routine/incident-rozbor","sla_seconds":3600`
	ruleWake    = `,"wake":[{"when":"any(state == \"critical\")","agent":"crew/devops"}]`
	ruleRefresh = `,"refresh":"on:panels-changed"`
	ruleLapse   = `,"on_failure":{"issue":"crew/devops"}`
)

func rulePanels(sensorRules, reportRules string) string {
	return `[{` + ruleSensor + sensorRules + `},{` + ruleReport + reportRules + `}]`
}

// newRuleRig is a crew-owned page every member of crew/lookout may edit: bob (a
// VIEWER), mia (a MANAGER) and the workspace OWNER who created it.
func newRuleRig(t *testing.T, panels string) *pageRefreshRig {
	t.Helper()
	rig := newPageRefreshRig(t, panels)
	pagesExec(t, rig.h, `UPDATE pages SET owner_user_id = NULL, owner_crew_id = 'crew-lookout' WHERE slug = 'flotila'`)
	pagesExec(t, rig.h, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-finance', ?, 'Finance', 'finance')`, rig.wsID)
	seedAgentRow(t, rig.h.db, "agent-finance-lead", rig.wsID, "crew-finance", "Finance Lead", "finance-lead", "LEAD")
	pagesSeedRoutine(t, rig.h, rig.wsID, "payroll")
	for id, role := range map[string]string{"bob": "VIEWER", "mia": "MANAGER"} {
		pagesMember(t, rig.h, rig.wsID, id, role)
		pagesExec(t, rig.h, `INSERT INTO crew_members (id, crew_id, user_id) VALUES (?, 'crew-lookout', ?)`, "cm-"+id, id)
	}
	rig.reg.Flush(context.Background())
	rig.enq.runs = nil
	return rig
}

func rulePatchAs(t *testing.T, rig *pageRefreshRig, user, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := pagesHumanRequest(t, "PATCH", "/api/v1/pages/flotila", rig.wsID, user, role, body)
	req.SetPathValue("slug", "flotila")
	rr := httptest.NewRecorder()
	rig.h.Update(rr, req)
	return rr
}

func ruleRollbackAs(t *testing.T, h *PageHandler, wsID, user, role, slug string, to int) *httptest.ResponseRecorder {
	t.Helper()
	req := pagesHumanRequest(t, "POST", "/api/v1/pages/"+slug+"/rollback", wsID, user, role, fmt.Sprintf(`{"to":%d}`, to))
	req.SetPathValue("slug", slug)
	rr := httptest.NewRecorder()
	h.Rollback(rr, req)
	return rr
}

func ruleWantCode(t *testing.T, what string, rr *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rr.Code != want {
		t.Fatalf("%s: status = %d, want %d; body: %s", what, rr.Code, want, rr.Body.String())
	}
}

// ruleRefused is a 403 that says who can do it.
func ruleRefused(t *testing.T, what string, rr *httptest.ResponseRecorder) {
	t.Helper()
	ruleWantCode(t, what, rr, http.StatusForbidden)
	if !strings.Contains(rr.Body.String(), "Ask a workspace manager or admin") {
		t.Fatalf("%s: the refusal does not say who can do it: %s", what, rr.Body.String())
	}
}

func ruleInboxNotices(t *testing.T, h *PageHandler) int {
	t.Helper()
	return pagesCountIn(t, h, `SELECT COUNT(*) FROM inbox_items WHERE source_id LIKE 'page-rule-held:%'`)
}

func (r *pageRefreshRig) issuesIn(t *testing.T, crewID string) int {
	t.Helper()
	return pagesCountIn(t, r.h, `SELECT COUNT(*) FROM missions WHERE crew_id = ? AND mission_type = 'issue'`, crewID)
}

// fireWake pushes a critical payload and delivers what matched.
func (r *pageRefreshRig) fireWake(t *testing.T) {
	t.Helper()
	pagesExec(t, r.h, `DELETE FROM page_panel_alerts`)
	r.h.clock.(*pagesFakeClock).advance(2 * time.Minute)
	ruleWantCode(t, "push", pagesPush(t, r.h, r.wsID, r.userID, "OWNER", "flotila", "sluzby",
		`{"items":[{"name":"api","state":"critical"}]}`), http.StatusOK)
	r.reg.Flush(context.Background())
}

// ── Saving ─────────────────────────────────────────────────────────────────

func TestPageRuleRights_AddingOrChangingNeedsTheRight(t *testing.T) {
	base := rulePanels(ruleWake+ruleLapse, ruleRefresh)
	cases := map[string]string{
		"wake crew":          strings.Replace(base, `"agent":"crew/devops"`, `"agent":"crew/finance"`, 1),
		"wake condition":     strings.Replace(base, `any(state`, `all(state`, 1),
		"wake producer":      strings.Replace(base, `script/watch.sh`, `script/other.sh`, 1),
		"on_failure crew":    strings.Replace(base, `"issue":"crew/devops"`, `"issue":"crew/finance"`, 1),
		"on_failure trigger": strings.Replace(base, `"sla_seconds":300`, `"sla_seconds":5`, 1),
		"refresh routine":    strings.Replace(base, `routine/incident-rozbor`, `routine/payroll`, 1),
		"refresh trigger":    strings.Replace(base, `on:panels-changed`, `on:wake`, 1),
	}
	for name, panels := range cases {
		t.Run(name, func(t *testing.T) {
			rig := newRuleRig(t, base)
			body := `{"panels":` + panels + `}`
			ruleRefused(t, "viewer", rulePatchAs(t, rig, "bob", "VIEWER", body))
			ruleWantCode(t, "manager", rulePatchAs(t, rig, "mia", "MANAGER", body), http.StatusOK)
		})
	}
	for name, panels := range map[string]string{
		"wake":       rulePanels(ruleWake, ""),
		"on_failure": rulePanels(ruleLapse, ""),
		"refresh":    rulePanels("", ruleRefresh),
	} {
		t.Run("add "+name, func(t *testing.T) {
			rig := newRuleRig(t, rulePanels("", ""))
			body := `{"panels":` + panels + `}`
			ruleRefused(t, "viewer", rulePatchAs(t, rig, "bob", "VIEWER", body))
			if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM automations`); n != 0 {
				t.Fatalf("a refused save left %d automations", n)
			}
			ruleWantCode(t, "manager", rulePatchAs(t, rig, "mia", "MANAGER", body), http.StatusOK)
		})
	}
}

// The capability that lets a MEMBER do it directly lets them write the rule.
func TestPageRuleRights_ACapabilityIsEnough(t *testing.T) {
	rig := newRuleRig(t, rulePanels("", ""))
	pagesExec(t, rig.h, `UPDATE workspace_members SET role = 'MEMBER', capabilities = '["chat","routine.run"]' WHERE user_id = 'bob'`)
	InvalidateCapabilityCache(rig.wsID, "bob")
	ruleRefused(t, "wake without issue.create", rulePatchAs(t, rig, "bob", "MEMBER", `{"panels":`+rulePanels(ruleWake, "")+`}`))
	ruleWantCode(t, "refresh with routine.run", rulePatchAs(t, rig, "bob", "MEMBER", `{"panels":`+rulePanels("", ruleRefresh)+`}`), http.StatusOK)
}

// Everything around an unchanged rule stays editable, and the rule keeps acting
// for the person who set it.
func TestPageRuleRights_UnrelatedEditsKeepTheRuleAndItsAuthor(t *testing.T) {
	base := rulePanels(ruleWake+ruleLapse, ruleRefresh)
	rig := newRuleRig(t, base)
	for name, body := range map[string]string{
		"rename":      `{"name":"Flotila 2"}`,
		"panel title": `{"panels":` + strings.Replace(base, `"id":"sluzby"`, `"id":"sluzby","title":"Services"`, 1) + `}`,
		"reordered":   `{"panels":[{` + ruleReport + ruleRefresh + `},{` + ruleSensor + ruleWake + ruleLapse + `}]}`,
		"nothing":     `{"panels":` + base + `}`,
	} {
		ruleWantCode(t, name, rulePatchAs(t, rig, "bob", "VIEWER", body), http.StatusOK)
	}
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM page_rule_authors WHERE set_by_user_id = ?`, rig.userID); n != 3 {
		t.Fatalf("rules still set by their author = %d, want 3", n)
	}
	rig.fireWake(t)
	if n := rig.issuesIn(t, "crew-devops"); n != 1 {
		t.Fatalf("issues after unrelated edits = %d, want 1", n)
	}
	// Removing a rule needs no right, and takes its record along.
	ruleWantCode(t, "remove", rulePatchAs(t, rig, "bob", "VIEWER", `{"panels":`+rulePanels("", "")+`}`), http.StatusOK)
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM page_rule_authors`); n != 0 {
		t.Fatalf("removed rules left %d records", n)
	}
}

func TestPageRuleRights_Create(t *testing.T) {
	rig := newRuleRig(t, rulePanels("", ""))
	pagesExec(t, rig.h, `UPDATE workspace_members SET role = 'MEMBER', capabilities = '["chat","page.create"]' WHERE user_id = 'bob'`)
	InvalidateCapabilityCache(rig.wsID, "bob")
	create := func(user, role, slug, panels string) *httptest.ResponseRecorder {
		req := pagesHumanRequest(t, "POST", "/api/v1/pages", rig.wsID, user, role, `{"slug":"`+slug+`","name":"New","panels":`+panels+`}`)
		rr := httptest.NewRecorder()
		rig.h.Create(rr, req)
		return rr
	}
	ruleRefused(t, "wake", create("bob", "MEMBER", "one", rulePanels(ruleWake, "")))
	ruleRefused(t, "refresh", create("bob", "MEMBER", "two", rulePanels("", ruleRefresh)))
	ruleWantCode(t, "no rules", create("bob", "MEMBER", "three", rulePanels("", "")), http.StatusCreated)
	ruleWantCode(t, "manager", create("mia", "MANAGER", "four", rulePanels(ruleWake, ruleRefresh)), http.StatusCreated)
}

func TestPageRuleRights_Rollback(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, "")) // version 1
	ruleWantCode(t, "remove the rule", rulePatchAs(t, rig, "bob", "VIEWER", `{"panels":`+rulePanels("", "")+`}`), http.StatusOK)
	ruleWantCode(t, "rename", rulePatchAs(t, rig, "bob", "VIEWER", `{"name":"Renamed"}`), http.StatusOK)

	ruleRefused(t, "rollback to the rule", ruleRollbackAs(t, rig.h, rig.wsID, "bob", "VIEWER", "flotila", 1))
	ruleWantCode(t, "rollback without rules", ruleRollbackAs(t, rig.h, rig.wsID, "bob", "VIEWER", "flotila", 2), http.StatusOK)
	ruleWantCode(t, "manager", ruleRollbackAs(t, rig.h, rig.wsID, "mia", "MANAGER", "flotila", 1), http.StatusOK)
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM page_rule_authors WHERE set_by_user_id = 'mia'`); n != 1 {
		t.Fatal("the restored rule does not act for the person who restored it")
	}
}

// An import activates no rule, whoever runs it: rules stay in the project draft
// until a publication, which asks for the right.
func TestPageRuleRights_ImportActivatesNoRule(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake+ruleLapse, ruleRefresh))
	bundle, _ := pagesExport(t, rig.h, rig.wsID, rig.userID, "flotila")
	before := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM automations`)
	ruleWantCode(t, "import", pagesImport(t, rig.h, rig.wsID, rig.userID, bundle, "copy", nil), http.StatusCreated)
	var spec string
	if err := rig.h.db.QueryRow(`SELECT spec_json FROM pages WHERE slug = 'copy'`).Scan(&spec); err != nil {
		t.Fatal(err)
	}
	rules, err := pageRulesOfSpec(spec)
	if err != nil || len(rules) != 0 {
		t.Fatalf("imported page declares rules %v (%v), want none", rules, err)
	}
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM automations`); n != before {
		t.Fatalf("import changed automations from %d to %d", before, n)
	}
}

func TestPageRuleRights_ProjectPublish(t *testing.T) {
	h, _, ws, user := reviewFixture(t)
	pagesMember(t, h, ws, "bob", "MEMBER")
	pagesExec(t, h, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-bob', 'crew-lookout', 'bob')`)
	pagesExec(t, h, `UPDATE pages SET owner_user_id = 'bob' WHERE slug = 'health'`) // the owner may publish
	ruleWantCode(t, "draft", projectPut(t, h, ws, user, "OWNER", "health", 0, projectTestSource()), http.StatusOK)

	var doc pages.Document
	if err := json.Unmarshal([]byte(reviewDraftWithRoutines(t, h, "health")), &doc); err != nil {
		t.Fatal(err)
	}
	doc.Spec.Panels[0].OnFailure = &pages.PanelOnFailure{Issue: "crew/lookout"}
	definition, _ := json.Marshal(doc)
	reviewSaveDefinition(t, h, ws, user, "health", 1, projectTestSource(), string(definition))
	build := reviewBuildRevision(t, h, ws, user, 2)
	zero := int64(0)
	publish := pageProjectPublishRequest{BuildID: build, ExpectedRevision: 2, ExpectedPublication: &zero, ReviewedCode: true}
	ruleRefused(t, "owner without the right", publishCall(t, h, ws, "bob", "MEMBER", "health", publish))
	ruleWantCode(t, "admin", publishCall(t, h, ws, user, "OWNER", "health", publish), http.StatusOK)
	if n := pagesCountIn(t, h, `SELECT COUNT(*) FROM page_rule_authors WHERE kind = 'on_failure' AND set_by_user_id = ?`, user); n != 1 {
		t.Fatal("the published rule does not act for its publisher")
	}

	// Publishing the same definition again is not an approval of its rules.
	pagesExec(t, h, `UPDATE page_rule_authors SET set_by_user_id = 'bob' WHERE kind = 'on_failure'`)
	one := int64(1)
	publish.ExpectedPublication = &one
	ruleWantCode(t, "publish again", publishCall(t, h, ws, user, "OWNER", "health", publish), http.StatusOK)
	if n := pagesCountIn(t, h, `SELECT COUNT(*) FROM page_rule_authors WHERE kind = 'on_failure' AND set_by_user_id = 'bob'`); n != 1 {
		t.Fatal("publishing an unchanged definition took the rule over")
	}
}

// An agent save with no person behind it: the crew's autonomy level admits the
// page, and a rule may do what the crew's agents may do themselves.
func TestPageRuleRights_AgentSaveUnderPolicy(t *testing.T) {
	h, wsID, crewID, agentID := pageInternalSaveFixture(t)
	pagesExec(t, h, `UPDATE crews SET autonomy_level = 'full' WHERE id = ?`, crewID)
	pagesExec(t, h, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-finance', ?, 'Finance', 'finance')`, wsID)
	pagesSeedRoutine(t, h, wsID, "payroll")
	save := func(name, rules string) *httptest.ResponseRecorder {
		body := `{"workspace_id":"` + wsID + `","crew_id":"` + crewID + `","agent_id":"` + agentID + `","name":"` + name + `",
			"panels":[{"id":"p1","schema":"status.v1","owner":"crew/eng-pages","producer":"routine/payroll","sla_seconds":30` + rules + `}]}`
		rr := httptest.NewRecorder()
		h.InternalSave(rr, httptest.NewRequest("POST", "/api/v1/internal/pages/save", strings.NewReader(body)))
		return rr
	}
	ruleRefused(t, "issue in another crew", save("Other", `,"on_failure":{"issue":"crew/finance"}`))
	ruleWantCode(t, "own crew and a routine", save("Own", `,"on_failure":{"issue":"crew/eng-pages"},"refresh":"on:panels-changed"`), http.StatusCreated)
	if n := pagesCountIn(t, h, `SELECT COUNT(*) FROM page_rule_authors WHERE set_by_crew_id = ? AND set_by_user_id IS NULL`, crewID); n != 2 {
		t.Fatalf("rules set by the crew = %d, want 2", n)
	}
}

// startRunAs starts a live run for a person holding the role. The run is bound
// to the membership it started under, so the binding follows the role change.
func startRunAs(t *testing.T, role string) *runScopeRig {
	t.Helper()
	g := runTokenSaveRig(t)
	g.start(t)
	mustExec(t, g.f.rig.db, `UPDATE workspace_members SET role = ?, capabilities = '["chat"]' WHERE user_id = ? AND workspace_id = ?`,
		role, g.f.a.HumanUserID, g.f.a.WorkspaceID)
	mustExec(t, g.f.rig.db, `UPDATE artifact_run_principals SET
		member_revision = (SELECT access_revision FROM workspace_members WHERE id = member_id),
		user_authority_revision = (SELECT CAST(authority_revision AS TEXT) FROM users WHERE id = human_user_id)`)
	InvalidateCapabilityCache(g.f.a.WorkspaceID, g.f.a.HumanUserID)
	return g
}

// With a person behind the run, their right decides.
func TestPageRuleRights_AgentSaveForAPerson(t *testing.T) {
	const rule = `,"on_failure":{"issue":"crew/principal-crew"}`
	t.Run("without the right", func(t *testing.T) {
		g := startRunAs(t, "MEMBER")
		ruleRefused(t, "with the token", g.saveBody(t, "Refused", g.runToken, rule))
		// Leaving the token out does not reach the crew's authority instead.
		ruleRefused(t, "no token", g.saveBody(t, "No token", "", rule))
		ruleRefused(t, "no token, wake", g.saveBody(t, "No token", "", strings.Replace(ruleWake, "crew/devops", "crew/principal-crew", 1)))
		ruleWantCode(t, "no token, no rule", g.save(t, "Plain", ""), http.StatusCreated)
	})
	t.Run("with the right", func(t *testing.T) {
		g := startRunAs(t, "MANAGER")
		ruleWantCode(t, "live run", g.saveBody(t, "Allowed", g.runToken, rule), http.StatusCreated)
		var by string
		if err := g.f.rig.db.QueryRow(`SELECT set_by_user_id FROM page_rule_authors`).Scan(&by); err != nil || by != g.f.a.HumanUserID {
			t.Fatalf("rule set by %q (%v), want the person the run answers to", by, err)
		}
		mustExec(t, g.f.rig.db, `UPDATE artifact_run_principals SET expires_at = '2020-01-01T00:00:00Z'`)
		ruleRefused(t, "expired run", g.saveBody(t, "Expired", g.runToken, rule))
		ruleWantCode(t, "expired run, no rule", g.save(t, "Expired plain", g.runToken), http.StatusCreated)
	})
}

// A routine's page.create comes from the host itself with the master token, names
// no person, and stays under the crew's policy.
func TestPageRuleRights_HostSaveStaysUnderCrewPolicy(t *testing.T) {
	g := runTokenSaveRig(t)
	h := &PageHandler{db: g.f.rig.db, logger: newTestLogger()}
	ctx := context.Background()
	if !h.artifactRunModesOn(ctx, g.f.a.WorkspaceID) {
		t.Fatal("the fixture's agent access modes are off")
	}
	if got := h.internalSaveRuleAuthor(ctx, g.f.a.WorkspaceID, "crew-x", nil); got.CrewID != "" || got.UserID != "" {
		t.Fatalf("a container save without a run names %+v", got)
	}
	if got := h.internalSaveRuleAuthor(context.WithValue(ctx, ctxInternalTokenMaster, true), g.f.a.WorkspaceID, "crew-x", nil); got.CrewID != "crew-x" {
		t.Fatalf("the host's own save names %+v, want the crew", got)
	}
}

// A run that has ended lends nobody's right.
func TestPageRuleRights_AgentSaveAfterTheRunEnded(t *testing.T) {
	g := startRunAs(t, "MANAGER")
	mustExec(t, g.f.rig.db, `INSERT INTO journal_entries (id, workspace_id, agent_id, trace_id, entry_type, severity, actor_type, summary)
		VALUES ('je-ended', ?, ?, ?, 'run.completed', 'info', 'system', 'done')`, g.f.a.WorkspaceID, g.f.a.AgentID, g.f.a.RunID)
	ruleRefused(t, "ended run", g.saveBody(t, "Ended", g.runToken, `,"on_failure":{"issue":"crew/principal-crew"}`))
}

// ── Firing ─────────────────────────────────────────────────────────────────

func TestPageRuleRights_FiringNeedsAnActiveAuthorWithTheRight(t *testing.T) {
	const demote = `UPDATE workspace_members SET role = 'VIEWER' WHERE user_id = 'mia'`
	const promote = `UPDATE workspace_members SET role = 'MANAGER' WHERE user_id = 'mia'`
	const suspend = `UPDATE users SET suspended_at = datetime('now') WHERE id = 'mia'`
	const reinstate = `UPDATE users SET suspended_at = NULL WHERE id = 'mia'`
	for name, change := range map[string][2]string{
		"demotion": {demote, promote}, "suspension": {suspend, reinstate},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newRuleRig(t, rulePanels("", ""))
			ruleWantCode(t, "set", rulePatchAs(t, rig, "mia", "MANAGER", `{"panels":`+rulePanels(ruleWake, ruleRefresh)+`}`), http.StatusOK)
			rig.reg.Flush(context.Background())
			if got := rig.enq.slugs(); len(got) != 1 {
				t.Fatalf("refresh by an active author enqueued %v, want one run", got)
			}
			rig.enq.runs = nil

			pagesExec(t, rig.h, change[0])
			InvalidateCapabilityCache(rig.wsID, "mia")
			rig.fireWake(t)
			// An unrelated panel edit by the OWNER fires the refresh; it does
			// not make the rule theirs.
			edited := strings.Replace(rulePanels(ruleWake, ruleRefresh), `"id":"sluzby"`, `"id":"sluzby","title":"Edited"`, 1)
			ruleWantCode(t, "edit", rulePatchAs(t, rig, rig.userID, "OWNER", `{"panels":`+edited+`}`), http.StatusOK)
			rig.reg.Flush(context.Background())
			if n := rig.issuesIn(t, "crew-devops"); n != 0 {
				t.Fatalf("the wake gate opened %d issues", n)
			}
			if got := rig.enq.slugs(); len(got) != 0 {
				t.Fatalf("the refresh ran %v", got)
			}
			if rig.spy.firstOfType(journalPageRuleHeld) == nil {
				t.Error("no journal entry says why the rule did not act")
			}
			if n := ruleInboxNotices(t, rig.h); n != 2 {
				t.Errorf("owner notices = %d, want one per rule", n)
			}
			rig.fireWake(t)
			if n := ruleInboxNotices(t, rig.h); n != 2 {
				t.Errorf("owner notices after a repeat = %d, want still 2", n)
			}

			pagesExec(t, rig.h, change[1])
			InvalidateCapabilityCache(rig.wsID, "mia")
			rig.fireWake(t)
			if n := rig.issuesIn(t, "crew-devops"); n != 1 {
				t.Fatalf("issues once the author is back = %d, want 1", n)
			}
		})
	}
}

// Saving the panels again without a change, by somebody who holds the right, is
// how a held rule is turned on. The same save by somebody without it is not.
func TestPageRuleRights_AnUnchangedPanelSaveApprovesAHeldRule(t *testing.T) {
	body := `{"panels":` + rulePanels(ruleWake, "") + `}`
	rig := newRuleRig(t, rulePanels("", ""))
	ruleWantCode(t, "set", rulePatchAs(t, rig, "mia", "MANAGER", body), http.StatusOK)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = 'mia'`)

	ruleWantCode(t, "viewer saves", rulePatchAs(t, rig, "bob", "VIEWER", body), http.StatusOK)
	ruleWantCode(t, "owner renames", rulePatchAs(t, rig, rig.userID, "OWNER", `{"name":"Other"}`), http.StatusOK)
	rig.fireWake(t)
	if n := rig.issuesIn(t, "crew-devops"); n != 0 {
		t.Fatalf("a held rule opened %d issues", n)
	}
	ruleWantCode(t, "owner saves the panels", rulePatchAs(t, rig, rig.userID, "OWNER", body), http.StatusOK)
	rig.fireWake(t)
	if n := rig.issuesIn(t, "crew-devops"); n != 1 {
		t.Fatalf("issues after the approval = %d, want 1", n)
	}

	// The rule was approved again, so stopping again is news again, once.
	before := ruleInboxNotices(t, rig.h)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = ?`, rig.userID)
	rig.checkWake(t)
	rig.checkWake(t)
	if n := ruleInboxNotices(t, rig.h) - before; n != 1 {
		t.Fatalf("notices for the second stop = %d, want 1", n)
	}
}

// checkWake asks what a firing wake gate asks, without a push.
func (r *pageRefreshRig) checkWake(t *testing.T) {
	t.Helper()
	var pageID string
	if err := r.h.db.QueryRow(`SELECT id FROM pages WHERE slug = 'flotila'`).Scan(&pageID); err != nil {
		t.Fatal(err)
	}
	_, err := r.h.checkPageRuleFiring(context.Background(), r.wsID, pageID, func(rule pageRule) bool { return rule.Kind == pageRuleWake })
	var held *errPageRuleHeld
	if !errors.As(err, &held) {
		t.Fatalf("the rule is not held: %v", err)
	}
}

// Going back to an identical definition is not an approval; saving it is.
func TestPageRuleRights_RollbackToTheSameDefinitionApprovesNothing(t *testing.T) {
	rig := newRuleRig(t, rulePanels("", ""))
	body := `{"panels":` + rulePanels(ruleWake, "") + `}`
	ruleWantCode(t, "set", rulePatchAs(t, rig, "mia", "MANAGER", body), http.StatusOK) // version 2
	ruleWantCode(t, "same again", rulePatchAs(t, rig, "mia", "MANAGER", body), http.StatusOK)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = 'mia'`)
	ruleWantCode(t, "rollback", ruleRollbackAs(t, rig.h, rig.wsID, rig.userID, "OWNER", "flotila", 2), http.StatusOK)
	rig.checkWake(t)
}

// The notice names the target, so it goes to people who manage the owning crew,
// one each, and to nobody else in the workspace.
func TestPageRuleRights_NoticeGoesToTheCrewsManagers(t *testing.T) {
	rig := newRuleRig(t, rulePanels("", ""))
	pagesMember(t, rig.h, rig.wsID, "max", "MANAGER") // in no crew
	pagesMember(t, rig.h, rig.wsID, "lea", "MEMBER")
	pagesExec(t, rig.h, `INSERT INTO crew_members (id, crew_id, user_id, role) VALUES ('cm-lea', 'crew-lookout', 'lea', 'MANAGER')`)
	ruleWantCode(t, "set", rulePatchAs(t, rig, rig.userID, "OWNER", `{"panels":`+rulePanels(ruleWake, "")+`}`), http.StatusOK)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = ?`, rig.userID)
	rig.checkWake(t)
	if got := ruleNoticeTargets(t, rig.h); got != "lea,mia" {
		t.Fatalf("notice went to %q, want the crew's managers lea and mia", got)
	}

	// Nobody active manages the crew: workspace admins look after it.
	pagesExec(t, rig.h, `DELETE FROM inbox_items`)
	pagesExec(t, rig.h, `DELETE FROM crew_members WHERE user_id IN ('mia', 'lea')`)
	rig.checkWake(t)
	if got := ruleNoticeTargets(t, rig.h); got != "role:ADMIN" {
		t.Fatalf("notice went to %q, want workspace admins", got)
	}
}

// A page's owner who may not open the panel hears that a rule is on hold, not
// what it is.
func TestPageRuleRights_NoticeWithholdsAPanelTheOwnerCannotOpen(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, ""))
	pagesExec(t, rig.h, `UPDATE pages SET owner_crew_id = NULL, owner_user_id = 'bob' WHERE slug = 'flotila'`)
	pagesExec(t, rig.h, `DELETE FROM crew_members WHERE user_id = 'bob'`)
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = ?`, rig.userID)
	rig.checkWake(t)
	var target, text string
	if err := rig.h.db.QueryRow(`SELECT target_user_id, title || body_md || COALESCE(payload_json, '') FROM inbox_items WHERE source_id LIKE 'page-rule-held:%'`).Scan(&target, &text); err != nil {
		t.Fatal(err)
	}
	if target != "bob" || strings.Contains(text, "sluzby") || strings.Contains(text, "devops") {
		t.Fatalf("notice to %q says %s", target, text)
	}
}

func ruleNoticeTargets(t *testing.T, h *PageHandler) string {
	t.Helper()
	var got string
	if err := h.db.QueryRow(`SELECT COALESCE(group_concat(who), '') FROM (
		SELECT COALESCE(NULLIF(target_user_id, ''), 'role:' || COALESCE(target_role, '')) AS who
		  FROM inbox_items WHERE source_id LIKE 'page-rule-held:%' ORDER BY who)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPageRuleRights_OnFailureStillReportsTheLapse(t *testing.T) {
	rig := newLapseRig(t, "ops")
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = datetime('now') WHERE id = ?`, rig.userID)
	rig.clock.advance(time.Hour)
	res, err := rig.h.SweepPanelFreshness(context.Background())
	if err != nil || res.Lapsed != 1 || res.Issues != 0 {
		t.Fatalf("sweep = %+v, %v; want one lapse and no issue", res, err)
	}
	if n := rig.issuesOn(t, rig.opsID); n != 0 {
		t.Fatalf("on_failure opened %d issues for a suspended author", n)
	}
	if n := ruleInboxNotices(t, rig.h); n != 1 {
		t.Fatalf("owner notices = %d, want 1", n)
	}
	// The lapse has been reported, so the author's return opens nothing for it.
	// The rule acts at the next one.
	pagesExec(t, rig.h, `UPDATE users SET suspended_at = NULL WHERE id = ?`, rig.userID)
	if res, err := rig.h.SweepPanelFreshness(context.Background()); err != nil || res.Issues != 0 {
		t.Fatalf("sweep of the reported lapse = %+v, %v", res, err)
	}
	pagesExec(t, rig.h, `DELETE FROM page_panel_alerts`)
	if res, err := rig.h.SweepPanelFreshness(context.Background()); err != nil || res.Issues != 1 {
		t.Fatalf("sweep of the next lapse = %+v, %v; want one issue", res, err)
	}
}

// ── Rules saved before authors were recorded ───────────────────────────────

func TestPageRuleRights_RulesWithoutARecordedAuthor(t *testing.T) {
	// Each case rewrites the history of a page whose rule has no row.
	cases := map[string]struct {
		history string
		issues  int
	}{
		"introduced by someone with the right": {`UPDATE page_versions SET author_user_id = 'mia'`, 1},
		"introduced by someone without it":     {`UPDATE page_versions SET author_user_id = 'bob'`, 0},
		"history trimmed":                      {`UPDATE page_versions SET seq = seq + 60`, 0},
		"author erased":                        {`UPDATE page_versions SET author_user_id = NULL`, 0},
		"agent has moved to the woken crew":    {`UPDATE page_versions SET author_user_id = NULL, author_agent_id = 'agent-devops-lead'`, 0},
		"saved by an agent of another crew":    {`UPDATE page_versions SET author_user_id = NULL, author_agent_id = 'agent-finance-lead'`, 0},
		"saved by the woken crew's own agent": {`UPDATE page_versions SET author_user_id = NULL, author_agent_id = 'agent-devops-lead';
			UPDATE pages SET owner_crew_id = 'crew-devops'`, 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rig := newRuleRig(t, rulePanels(ruleWake, ""))
			pagesExec(t, rig.h, tc.history)
			pagesExec(t, rig.h, `DELETE FROM page_rule_authors`)

			rig.fireWake(t)
			if n := rig.issuesIn(t, "crew-devops"); n != tc.issues {
				t.Fatalf("issues = %d, want %d", n, tc.issues)
			}
			if n := ruleInboxNotices(t, rig.h); n != 1-tc.issues {
				t.Fatalf("owner notices = %d, want %d", n, 1-tc.issues)
			}
			// A rename settles the author it can establish; it approves nothing.
			ruleWantCode(t, "rename", rulePatchAs(t, rig, rig.userID, "OWNER", `{"name":"Other"}`), http.StatusOK)
			pagesExec(t, rig.h, `DELETE FROM missions`)
			rig.fireWake(t)
			if n := rig.issuesIn(t, "crew-devops"); n != tc.issues {
				t.Fatalf("issues after a rename = %d, want %d", n, tc.issues)
			}
			ruleWantCode(t, "approve", rulePatchAs(t, rig, rig.userID, "OWNER", `{"panels":`+rulePanels(ruleWake, "")+`}`), http.StatusOK)
			pagesExec(t, rig.h, `DELETE FROM missions`)
			rig.fireWake(t)
			if n := rig.issuesIn(t, "crew-devops"); n != 1 {
				t.Fatalf("issues after an approval = %d, want 1", n)
			}
		})
	}
}

// A server from before the table saves versions and leaves rows behind. A row
// says nothing about a rule removed and added again since.
func TestPageRuleRights_ARowDoesNotOutliveItsRule(t *testing.T) {
	rig := newRuleRig(t, rulePanels(ruleWake, ""))
	var pageID, with string
	if err := rig.h.db.QueryRow(`SELECT id, spec_json FROM pages WHERE slug = 'flotila'`).Scan(&pageID, &with); err != nil {
		t.Fatal(err)
	}
	pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_at = '2026-01-01T00:00:00Z'`)
	pagesExec(t, rig.h, `UPDATE page_versions SET created_at = '2026-01-01T00:00:00Z'`)
	version := func(seq int, author, spec string) {
		pagesExec(t, rig.h, `INSERT INTO page_versions (page_id, seq, spec_json, author_user_id, created_at) VALUES (?, ?, ?, ?, ?)`,
			pageID, seq, spec, author, fmt.Sprintf("2026-01-0%dT00:00:00Z", seq))
	}
	version(2, "bob", with)
	rule := func() pageRuleRecord {
		t.Helper()
		rules, err := pageRulesOfSpec(with)
		if err != nil {
			t.Fatal(err)
		}
		records, err := rig.h.pageRuleRecords(context.Background(), rig.wsID, &pageRecord{ID: pageID, OwnerCrewID: "crew-lookout"}, rules)
		if err != nil {
			t.Fatal(err)
		}
		return records[rules[0].key()]
	}
	if got := rule(); got.author.UserID != rig.userID {
		t.Fatalf("a rule that was never removed belongs to %q", got.author.UserID)
	}
	version(3, "bob", strings.Replace(with, `"wake"`, `"x-wake"`, 1))
	version(4, "bob", with)
	if got := rule(); got.author.UserID != "bob" {
		t.Fatalf("a rule added again belongs to %q, want bob", got.author.UserID)
	}
	rig.checkWake(t)
	// The next save settles the row on the author found.
	ruleWantCode(t, "rename", rulePatchAs(t, rig, rig.userID, "OWNER", `{"name":"Other"}`), http.StatusOK)
	if n := pagesCountIn(t, rig.h, `SELECT COUNT(*) FROM page_rule_authors WHERE set_by_user_id = 'bob'`); n != 1 {
		t.Fatal("the older row was kept")
	}
	rig.checkWake(t)
}

// Other automations are not page rules and pass straight through.
func TestPagesRefreshEnqueuerPassesOtherAutomations(t *testing.T) {
	rig := newRuleRig(t, rulePanels("", ""))
	enq := NewPagesRefreshEnqueuer(rig.h.db, rig.enq, nil, newTestLogger())
	if _, ok, err := enq.Enqueue(context.Background(), pipeline.PendingRun{WorkspaceID: rig.wsID, TriggeredVia: pipeline.TriggeredViaAutomation, TriggeredByID: "aut_other"}); err != nil || !ok {
		t.Fatalf("an ordinary automation was held: %v, %v", ok, err)
	}
	if _, _, err := enq.Enqueue(context.Background(), pipeline.PendingRun{WorkspaceID: rig.wsID, TriggeredVia: pipeline.TriggeredViaAutomation, TriggeredByID: "aut_pgw_gone"}); err == nil {
		t.Fatal("a refresh rule no page declares was enqueued")
	}
}
