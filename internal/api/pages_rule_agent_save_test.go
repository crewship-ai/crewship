package api

// The rules of a page an agent or a routine saves wait for a person
// (pages_rule_rights.go, docs/specs/pages.md §7.1d).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/policy"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

const agentRule = `,"on_failure":{"issue":"crew/principal-crew"}`

// startRunAs starts a live run for a person holding the role, in a crew that may
// save pages on its own.
func startRunAs(t *testing.T, role string) *runScopeRig {
	t.Helper()
	g := newRunScopeRig(t, func(f *artifactPrincipalFixture) {
		mustExec(t, f.rig.db, `UPDATE workspace_members SET role = ?, capabilities = '["chat"]' WHERE user_id = ? AND workspace_id = ?`,
			role, f.a.HumanUserID, f.a.WorkspaceID)
		mustExec(t, f.rig.db, `INSERT OR IGNORE INTO crew_members (id, crew_id, user_id) VALUES ('cm-run-person', ?, ?)`, f.a.CrewID, f.a.HumanUserID)
		InvalidateCapabilityCache(f.a.WorkspaceID, f.a.HumanUserID)
		receipt, err := chataudience.CaptureTrusted(t.Context(), f.rig.db, f.a.ChatID, f.a.HumanUserID, nil)
		if err != nil || receipt == nil {
			t.Fatalf("receipt: %+v %v", receipt, err)
		}
		f.receipt = receipt
	})
	mustExec(t, g.f.rig.db, `UPDATE crews SET autonomy_level = 'full' WHERE id = ?`, g.f.a.CrewID)
	g.start(t)
	// An approval goes on the chain the run's entries are signed with.
	writer := journal.NewWriter(g.f.rig.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
	t.Cleanup(func() { writer.Close() })
	g.f.pages.SetJournal(writer)
	return g
}

func (g *runScopeRig) modesOff(t *testing.T) {
	t.Helper()
	mustExec(t, g.f.rig.db, `UPDATE feature_flag_overrides SET enabled = 0 WHERE flag_id = 'ff_artifact_agent_access_modes'`)
	if g.f.pages.artifactRunModesOn(t.Context(), g.f.a.WorkspaceID) {
		t.Fatal("agent access modes are on")
	}
}

func (g *runScopeRig) ruleSetBy(t *testing.T) string {
	t.Helper()
	var by string
	if err := g.f.rig.db.QueryRow(`SELECT COALESCE(set_by_user_id, 'agent:' || set_by_agent_id) FROM page_rule_authors ORDER BY rowid DESC LIMIT 1`).Scan(&by); err != nil {
		t.Fatal(err)
	}
	return by
}

// onHold checks that the save went through and its rule waits for approval: it
// belongs to nobody, does not act, and its people were told once.
func (g *runScopeRig) onHold(t *testing.T, what string, rr *httptest.ResponseRecorder) string {
	t.Helper()
	ruleWantCode(t, what, rr, http.StatusCreated)
	return g.newestOnHold(t, what)
}

func (g *runScopeRig) newestOnHold(t *testing.T, what string) string {
	t.Helper()
	var pageID, by string
	if err := g.f.rig.db.QueryRow(`SELECT page_id, COALESCE(set_by_user_id, '') || COALESCE(set_by_agent_id, '') FROM page_rule_authors ORDER BY rowid DESC LIMIT 1`).Scan(&pageID, &by); err != nil || by != "" {
		t.Fatalf("%s: rule set by %q (%v), want nobody", what, by, err)
	}
	told := func() (n int) {
		if err := g.f.rig.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE source_id LIKE 'page-rule-held:' || ? || ':%'`, pageID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := told()
	if before == 0 {
		t.Fatalf("%s: nobody was told", what)
	}
	if g.fires(t, pageID) {
		t.Fatalf("%s: the rule acts", what)
	}
	if after := told(); after != before {
		t.Fatalf("%s: %d messages after the rule matched, %d before", what, after, before)
	}
	return pageID
}

func (g *runScopeRig) patch(t *testing.T, slug, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := pagesHumanRequest(t, "PATCH", "/api/v1/pages/"+slug, g.f.a.WorkspaceID, g.f.a.HumanUserID, "ADMIN", body)
	req.SetPathValue("slug", slug)
	return newRecorderFor(g.f.pages.Update, req)
}

func agentPanels(fields string) string {
	return `{"panels":[{"id":"p1","schema":"status.v1","owner":"crew/principal-crew","producer":"agent/principal-agent","sla_seconds":30,"span":4` + fields + `}]}`
}

// approve is what the notice asks for: open the page and allow each rule listed.
func (g *runScopeRig) approve(t *testing.T, slug string) {
	t.Helper()
	req := pagesHumanRequest(t, "GET", "/api/v1/pages/"+slug, g.f.a.WorkspaceID, g.f.a.HumanUserID, "ADMIN", "")
	req.SetPathValue("slug", slug)
	held := rulesOnHoldIn(t, "open", newRecorderFor(g.f.pages.Get, req))
	if len(held) == 0 {
		t.Fatal("the page lists no rule on hold")
	}
	ruleWantCode(t, "allow", g.patch(t, slug, ruleApproval(held...)), http.StatusOK)
}

func (g *runScopeRig) fires(t *testing.T, pageID string) bool {
	t.Helper()
	found, err := g.f.pages.checkPageRuleFiring(t.Context(), g.f.a.WorkspaceID, pageID, func(pageRule) bool { return true })
	var held *errPageRuleHeld
	if err != nil && !errors.As(err, &held) {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("the page declares no rule")
	}
	return err == nil
}

// Neither the person whose run it is, nor a crew that may do everything on its
// own, nor a valid run token approves a rule.
func TestPageRuleRights_AgentSaveIsOnHold(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *runScopeRig){
		"modes on":  func(*testing.T, *runScopeRig) {},
		"modes off": func(t *testing.T, g *runScopeRig) { g.modesOff(t) },
	} {
		t.Run(name, func(t *testing.T) {
			g := startRunAs(t, "ADMIN")
			prepare(t, g)
			rr := g.saveBody(t, "Chat", g.runToken, agentRule)
			g.onHold(t, "an admin's chat run", rr)
			var saved struct {
				RulesOnHoldCount   int    `json:"rules_on_hold_count"`
				RulesOnHoldMessage string `json:"rules_on_hold_message"`
				Slug               string `json:"slug"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &saved); err != nil || saved.Slug != "chat" || saved.RulesOnHoldCount != 1 ||
				!strings.Contains(saved.RulesOnHoldMessage, "on hold until a person approves") {
				t.Fatalf("the answer does not say the rule is on hold: %+v, %v", saved, err)
			}
			g.onHold(t, "no token", g.saveBody(t, "No token", "", agentRule))
			g.onHold(t, "wake", g.saveBody(t, "Wake", g.runToken, strings.Replace(ruleWake, "crew/devops", "crew/principal-crew", 1)))
			g.onHold(t, "public", g.saveBody(t, "Public", g.runToken, `,"public":true`))
			plain := g.save(t, "Plain", "")
			ruleWantCode(t, "no rule", plain, http.StatusCreated)
			if strings.Contains(plain.Body.String(), "on_hold") {
				t.Fatalf("a page without rules has one on hold: %s", plain.Body)
			}
		})
	}
}

// The same inside delegated work, although the run carries the chat of an admin.
func TestPageRuleRights_DelegatedRunSaveIsOnHold(t *testing.T) {
	g := startRunAs(t, "ADMIN")
	tx, err := g.f.rig.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	origin, err := runauthority.CaptureOrigin(t.Context(), tx, g.f.a.RunID, g.f.a.AgentID, g.f.a.WorkspaceID)
	if err != nil || origin.ID == "" {
		t.Fatalf("origin: %+v, %v", origin, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, trigger := range []string{"ASSIGNMENT", "ROUTINE", "SCHEDULED", "WEBHOOK"} {
		run := "child-" + strings.ToLower(trigger)
		payload, _ := json.Marshal(map[string]any{"trigger_type": trigger, "host_admitted": true, "chat_origin_id": origin.ID})
		mustExec(t, g.f.rig.db, `INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, trace_id, entry_type, severity, actor_type, summary, payload)
			VALUES (?, ?, ?, ?, ?, 'run.started', 'info', 'sidecar', 'start', ?)`, "je-"+run, g.f.a.WorkspaceID, g.f.a.CrewID, g.f.a.AgentID, run, string(payload))
		t.Run(trigger, func(t *testing.T) {
			g.onHold(t, trigger, g.saveBody(t, "From "+trigger, g.tokenFor(run), agentRule))
		})
	}
}

// A routine's own page.create, through the executor and the host's dispatcher.
func TestPageRuleRights_RoutineSaveIsOnHold(t *testing.T) {
	g := startRunAs(t, "ADMIN")
	db, ws, person := g.f.rig.db, g.f.a.WorkspaceID, g.f.a.HumanUserID
	server := httptest.NewServer(g.router)
	t.Cleanup(server.Close)
	store := pipeline.NewStore(db)
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
	t.Cleanup(func() { writer.Close() })
	store.SetAuditJournal(writer)
	runs := pipeline.NewRunStore(db)
	exec := pipeline.NewExecutor(store, pipeline.NewResolver(db), nil, nil).WithRunStore(runs).
		WithCrewshipActions(newCrewshipActions(server.URL, runTokenSaveMaster, policy.NewResolver(db), db, newTestLogger()))
	save := func(name string, author pipeline.AuthorMeta, sourceRun string) *pipeline.Pipeline {
		t.Helper()
		now := time.Now()
		author.CrewID = g.f.a.CrewID
		in := pipeline.SaveInput{WorkspaceID: ws, Slug: "builder", Name: "Builder", Author: author, LastTestRunAt: &now, LastTestRunPassed: true,
			DefinitionJSON: `{"dsl_version":"1.0","name":"builder","steps":[{"id":"s","type":"crewship","action":"page.create","args":{"name":"` + name + `",
				"panels":[{"id":"p1","schema":"status.v1","owner":"crew/principal-crew","producer":"agent/principal-agent","sla_seconds":30` + agentRule + `}]}}]}`}
		if sourceRun != "" {
			in.SourceRunID, in.SourceAgentID = sourceRun, g.f.a.AgentID
		}
		p, err := store.Save(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	run := func(what string, in pipeline.RunInput) {
		t.Run(what, func(t *testing.T) {
			in.WorkspaceID, in.Mode = ws, pipeline.ModeRun
			if res, err := exec.Run(context.Background(), in); err != nil || res.Status != "COMPLETED" {
				t.Fatalf("%+v, %v", res, err)
			}
			g.newestOnHold(t, what)
		})
	}
	agent := pipeline.AuthorMeta{AgentID: g.f.a.AgentID, Via: pipeline.AuthoredViaAgent}
	human := pipeline.AuthorMeta{UserID: person, Via: pipeline.AuthoredViaUser}

	// A routine an admin's chat asked for, then rewritten without that chat: the
	// stored origin still names the admin.
	p := save("One", agent, g.f.a.RunID)
	run("asked for in an admin's chat", pipeline.RunInput{PipelineID: p.ID})
	p = save("Two", human, "")
	run("rewritten since", pipeline.RunInput{PipelineID: p.ID, TriggeredVia: pipeline.TriggeredViaWebhook, TriggeredByID: "wh"})
	save("Three", human, "")
	run("started by an admin", pipeline.RunInput{PipelineID: p.ID, InvokingUserID: person})
	save("Four", human, "")
	run("started by nobody known", pipeline.RunInput{PipelineID: p.ID})

	// A run the server restarted in the middle of.
	p = save("Five", human, "")
	if err := runs.Insert(t.Context(), &pipeline.RunRecord{ID: "run_resumed", WorkspaceID: ws, PipelineID: p.ID, PipelineSlug: p.Slug, Status: pipeline.RunStatusRunning,
		Mode: pipeline.ModeRun, StartedAt: time.Now().Add(-time.Minute), DefinitionHash: p.DefinitionHash, TriggeredVia: pipeline.TriggeredViaWebhook, TriggeredByID: "wh"}); err != nil {
		t.Fatal(err)
	}
	if resumed, interrupted, err := exec.ResumeInterruptedRuns(context.Background(), newTestLogger()); err != nil || resumed != 1 || interrupted != 0 {
		t.Fatalf("resumed %d, interrupted %d, %v", resumed, interrupted, err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		rec, err := runs.Get(t.Context(), "run_resumed")
		if err == nil && rec.Status == pipeline.RunStatusCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resumed run: %+v, %v", rec, err)
		}
	}
	g.newestOnHold(t, "resumed")
	if n := g.pageCount(t); n != 5 {
		t.Fatalf("pages = %d, want 5", n)
	}
}

// Agents and routines create pages; none of their doors changes the definition of
// one that exists. The first half tries the doors, the second fails when a new
// writer of pages.spec_json appears, so that it has to decide about rules too.
func TestPageRuleRights_AgentsCannotChangeAStoredDefinition(t *testing.T) {
	g := startRunAs(t, "ADMIN")
	db := g.f.rig.db
	pageID := g.onHold(t, "save", g.saveBody(t, "Kept", g.runToken, agentRule))
	g.approve(t, "kept")
	stored := func() (spec string) {
		if err := db.QueryRow(`SELECT spec_json FROM pages WHERE id = ?`, pageID).Scan(&spec); err != nil {
			t.Fatal(err)
		}
		return spec
	}
	before := stored()
	ruleWantCode(t, "saving the slug again", g.saveBody(t, "Kept", g.runToken, `,"title":"Other"`), http.StatusConflict)
	for _, call := range [][2]string{{"PATCH", "/api/v1/pages/kept"}, {"POST", "/api/v1/pages/kept/rollback"}, {"POST", "/api/v1/pages/kept/project/publish"}} {
		for _, token := range []string{g.runToken, g.crewTok} {
			req := httptest.NewRequest(call[0], call[1]+"?workspace_id="+g.f.a.WorkspaceID, strings.NewReader(`{"panels":[],"to":1}`))
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Internal-Token", g.crewTok)
			ruleWantCode(t, call[0]+" "+call[1], newRecorderFor(g.router.ServeHTTP, req), http.StatusUnauthorized)
		}
	}
	if stored() != before || !g.fires(t, pageID) || g.ruleSetBy(t) != g.f.a.HumanUserID {
		t.Fatal("an agent changed an approved page")
	}

	writers := map[string]bool{"pages_handler.go": true, "pages_versions.go": true, "pages_project_publish.go": true}
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal("no sources", err)
	}
	update := regexp.MustCompile(`(?s)UPDATE pages SET[^` + "`" + `]*spec_json\s*=\s*\?,`)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if update.Match(src) != writers[file] {
			t.Errorf("%s: writes a stored definition = %v; every such writer calls authorizePageRules for a signed-in person", file, !writers[file])
		}
	}
}

// An agent's version from before authors were recorded acts for that agent. A new save is told apart by its rows, whatever happens to the page.
func TestPageRuleRights_NewAgentSaveIsNotHistory(t *testing.T) {
	g := startRunAs(t, "ADMIN")
	db := g.f.rig.db
	pageID := g.onHold(t, "save", g.saveBody(t, "New", g.runToken, agentRule))
	ruleWantCode(t, "rename", g.patch(t, "new", `{"name":"Renamed"}`), http.StatusOK)
	ruleWantCode(t, "another panel edit", g.patch(t, "new", agentPanels(agentRule+`,"title":"Edited"`)), http.StatusOK)
	if g.fires(t, pageID) {
		t.Fatal("a later edit turned the rule on")
	}
	var agents int
	if err := db.QueryRow(`SELECT COUNT(*) FROM page_rule_authors WHERE set_by_agent_id IS NOT NULL`).Scan(&agents); err != nil || agents != 0 {
		t.Fatalf("rules given to an agent: %d, %v", agents, err)
	}
	// The same page as an older server left it: no row.
	mustExec(t, db, `DELETE FROM page_rule_authors`)
	mustExec(t, db, `DELETE FROM page_versions WHERE seq > 1`)
	if !g.fires(t, pageID) {
		t.Fatal("a rule from before the upgrade stopped")
	}
}

// A rule on hold waits for somebody to allow it. Gaining the right is not that,
// and neither is any save, of something else or of the same panels.
func TestPageRuleRights_OnHoldUntilApproved(t *testing.T) {
	g := startRunAs(t, "MEMBER")
	db, ws, person := g.f.rig.db, g.f.a.WorkspaceID, g.f.a.HumanUserID
	pageID := g.onHold(t, "agent save", g.saveBody(t, "Waiting", g.runToken, agentRule))
	mustExec(t, db, `UPDATE workspace_members SET role = 'ADMIN' WHERE user_id = ? AND workspace_id = ?`, person, ws)
	InvalidateCapabilityCache(ws, person)
	if g.fires(t, pageID) {
		t.Fatal("the rule started acting when its person gained the right")
	}
	ruleWantCode(t, "rename", g.patch(t, "waiting", `{"name":"Still waiting"}`), http.StatusOK)
	if g.fires(t, pageID) {
		t.Fatal("a rename approved the rule")
	}
	ruleWantCode(t, "same panels", g.patch(t, "waiting", agentPanels(agentRule)), http.StatusOK)
	ruleWantCode(t, "panel title", g.patch(t, "waiting", agentPanels(agentRule+`,"title":"Fixed"`)), http.StatusOK)
	if g.fires(t, pageID) {
		t.Fatal("an ordinary save approved the rule")
	}
	g.approve(t, "waiting")
	if !g.fires(t, pageID) || g.ruleSetBy(t) != person {
		t.Fatal("allowing the rule did not turn it on")
	}
}

// An agent's older rule needs its crew to own the page and to be allowed to save
// pages on its own, both now.
func TestPageRuleRights_AgentRuleFollowsTheCrewsPolicy(t *testing.T) {
	for name, change := range map[string][2]string{
		"autonomy lowered": {`UPDATE crews SET autonomy_level = 'guided' WHERE id = 'crew-devops'`, `UPDATE crews SET autonomy_level = 'full' WHERE id = 'crew-devops'`},
		"page moved":       {`UPDATE pages SET owner_crew_id = 'crew-lookout'`, `UPDATE pages SET owner_crew_id = 'crew-devops'`},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newRuleRig(t, rulePanels(ruleWake, ""))
			pagesExec(t, rig.h, `UPDATE crews SET autonomy_level = 'full'`)
			pagesExec(t, rig.h, `UPDATE pages SET owner_crew_id = 'crew-devops'`)
			pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL, set_by_agent_id = 'agent-devops-lead'`)
			rig.fireWake(t)
			if n := rig.issuesIn(t, "crew-devops"); n != 1 {
				t.Fatalf("issues under the policy = %d, want 1", n)
			}
			pagesExec(t, rig.h, change[0])
			rig.checkWake(t)
			if n := ruleInboxNotices(t, rig.h); n == 0 {
				t.Fatal("nobody was told")
			}
			pagesExec(t, rig.h, change[1])
			pagesExec(t, rig.h, `DELETE FROM missions`)
			rig.fireWake(t)
			if n := rig.issuesIn(t, "crew-devops"); n != 1 {
				t.Fatalf("issues after the change back = %d, want 1", n)
			}
		})
	}
}

// Agents, routines and services have no way to approve: both of their doors
// refuse the field, and the page stays as it was.
func TestPageRuleRights_AgentsCannotApprove(t *testing.T) {
	g := startRunAs(t, "ADMIN")
	before := g.pageCount(t)
	const approval = `"approve_rules":[{"panel":"p1","rule":"on_failure","hash":"x"}]`
	for name, field := range map[string]string{"a rule": approval, "an empty list": `"approve_rules":[]`} {
		body := `{"workspace_id":"` + g.f.a.WorkspaceID + `","crew_id":"` + g.f.a.CrewID + `","agent_id":"` + g.f.a.AgentID + `",`
		save := httptest.NewRequest("POST", "/api/v1/internal/pages/save", strings.NewReader(body+`"name":"Mine","panels":[{"id":"p1"}],`+field+`}`))
		rr := newRecorderFor(g.f.pages.InternalSave, save)
		ruleWantCode(t, "save, "+name, rr, http.StatusForbidden)
		if !strings.Contains(rr.Body.String(), "Only a person can approve") {
			t.Fatalf("the refusal does not say why: %s", rr.Body)
		}
		for _, operation := range []string{"init", "read", "save", "build", "status", "check"} {
			call := httptest.NewRequest("POST", "/api/v1/internal/pages/project", strings.NewReader(body+`"slug":"mine","operation":"`+operation+`",`+field+`}`))
			rr := newRecorderFor(g.f.pages.InternalProject, call)
			ruleWantCode(t, operation+", "+name, rr, http.StatusForbidden)
			if !strings.Contains(rr.Body.String(), "Only a person can approve") {
				t.Fatalf("%s: the refusal does not say why: %s", operation, rr.Body)
			}
		}
	}
	if n := g.pageCount(t); n != before {
		t.Fatalf("pages = %d, want %d", n, before)
	}
	// The decision itself refuses a caller that is no person.
	plan, err := g.f.pages.authorizePageRules(t.Context(), g.f.a.WorkspaceID, &pageRecord{}, "", &pages.Document{}, pageRuleSave{Approve: []pageRuleApproval{{}}})
	if err != nil || plan.refusal != pageRuleApprovalForPeople {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
}
