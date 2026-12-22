package api

// Whom the rules of an agent-saved page act for (pages_rule_agent_author.go).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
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
		InvalidateCapabilityCache(f.a.WorkspaceID, f.a.HumanUserID)
		receipt, err := chataudience.CaptureTrusted(t.Context(), f.rig.db, f.a.ChatID, f.a.HumanUserID, nil)
		if err != nil || receipt == nil {
			t.Fatalf("receipt: %+v %v", receipt, err)
		}
		f.receipt = receipt
	})
	mustExec(t, g.f.rig.db, `UPDATE crews SET autonomy_level = 'full' WHERE id = ?`, g.f.a.CrewID)
	g.start(t)
	return g
}

func (g *runScopeRig) modesOff(t *testing.T) {
	t.Helper()
	mustExec(t, g.f.rig.db, `UPDATE feature_flag_overrides SET enabled = 0 WHERE flag_id = 'ff_artifact_agent_access_modes'`)
	if on, err := g.f.pages.artifactRunModes(t.Context(), g.f.a.WorkspaceID); err != nil || on {
		t.Fatalf("agent access modes: %v, %v", on, err)
	}
}

func (g *runScopeRig) ruleSetBy(t *testing.T) string {
	t.Helper()
	var by string
	if err := g.f.rig.db.QueryRow(`SELECT COALESCE(set_by_user_id, 'crew:' || set_by_crew_id) FROM page_rule_authors ORDER BY rowid DESC LIMIT 1`).Scan(&by); err != nil {
		t.Fatal(err)
	}
	return by
}

// The right of the person behind a live run decides, whatever the workspace's
// agent access modes, and whether or not the run was admitted for artifacts.
func TestPageRuleRights_AgentSaveForAPerson(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *runScopeRig){
		"modes on":  func(*testing.T, *runScopeRig) {},
		"modes off": func(t *testing.T, g *runScopeRig) { g.modesOff(t) },
		"modes off, no artifact admission": func(t *testing.T, g *runScopeRig) {
			g.modesOff(t)
			mustExec(t, g.f.rig.db, `DELETE FROM artifact_run_principals`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := startRunAs(t, "MEMBER")
			prepare(t, g)
			ruleRefused(t, "person without the right", g.saveBody(t, "Refused", g.runToken, agentRule))
			// Leaving the token out does not reach the crew's authority instead.
			ruleRefused(t, "no token", g.saveBody(t, "No token", "", agentRule))
			ruleRefused(t, "no token, wake", g.saveBody(t, "No token", "", strings.Replace(ruleWake, "crew/devops", "crew/principal-crew", 1)))
			ruleWantCode(t, "no token, no rule", g.save(t, "Plain", ""), http.StatusCreated)

			g = startRunAs(t, "MANAGER")
			prepare(t, g)
			ruleWantCode(t, "person with the right", g.saveBody(t, "Allowed", g.runToken, agentRule), http.StatusCreated)
			if by := g.ruleSetBy(t); by != g.f.a.HumanUserID {
				t.Fatalf("rule set by %q, want the person the run answers to", by)
			}
			mustExec(t, g.f.rig.db, `INSERT INTO journal_entries (id, workspace_id, agent_id, trace_id, entry_type, severity, actor_type, summary)
				VALUES ('je-ended', ?, ?, ?, 'run.completed', 'info', 'system', 'done')`, g.f.a.WorkspaceID, g.f.a.AgentID, g.f.a.RunID)
			ruleRefused(t, "ended run", g.saveBody(t, "Ended", g.runToken, agentRule))
			ruleWantCode(t, "ended run, no rule", g.save(t, "Ended plain", g.runToken), http.StatusCreated)
		})
	}
	t.Run("expired", func(t *testing.T) {
		g := startRunAs(t, "MANAGER")
		mustExec(t, g.f.rig.db, `UPDATE artifact_run_principals SET expires_at = '2020-01-01T00:00:00Z'`)
		ruleRefused(t, "expired run", g.saveBody(t, "Expired", g.runToken, agentRule))
	})
}

// An agent's own run inside a routine answers for whoever started the routine.
func TestPageRuleRights_AgentSaveInsideARoutine(t *testing.T) {
	for name, tc := range map[string]struct {
		trigger, actingFor string
		host               bool
		want               string // "" is a refusal
	}{
		"routine a schedule started":     {"ROUTINE", pipeline.ActingForUnattended, true, "crew"},
		"routine a manager started":      {"ROUTINE", "user:PERSON", true, "person"},
		"routine nobody vouches for":     {"ROUTINE", "", true, ""},
		"agent schedule":                 {"SCHEDULED", "", true, "crew"},
		"delegated by an unknown chat":   {"ASSIGNMENT", "", true, ""},
		"start not admitted by the host": {"ROUTINE", pipeline.ActingForUnattended, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := startRunAs(t, "MANAGER")
			mustExec(t, g.f.rig.db, `DELETE FROM artifact_run_principals`)
			payload, _ := json.Marshal(map[string]any{"trigger_type": tc.trigger, "host_admitted": tc.host,
				"metadata": map[string]any{"acting_for": strings.Replace(tc.actingFor, "PERSON", g.f.a.HumanUserID, 1)}})
			// The journal is append-only, so this is another run of the agent.
			mustExec(t, g.f.rig.db, `INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, trace_id, entry_type, severity, actor_type, summary, payload)
				VALUES ('je-routine', ?, ?, ?, 'routine-child', 'run.started', 'info', 'sidecar', 'start', ?)`, g.f.a.WorkspaceID, g.f.a.CrewID, g.f.a.AgentID, string(payload))
			rr := g.saveBody(t, "From a routine", g.tokenFor("routine-child"), agentRule)
			if tc.want == "" {
				ruleRefused(t, name, rr)
				return
			}
			ruleWantCode(t, name, rr, http.StatusCreated)
			want := map[string]string{"crew": "crew:" + g.f.a.CrewID, "person": g.f.a.HumanUserID}[tc.want]
			if by := g.ruleSetBy(t); by != want {
				t.Fatalf("rule set by %q, want %q", by, want)
			}
		})
	}
}

// A routine's page.create, through the host's own dispatcher.
func TestPageRuleRights_RoutinePageCreate(t *testing.T) {
	setup := func(t *testing.T, role string) (g *runScopeRig, origin string, create func(name, origin, actingFor string) error) {
		g = startRunAs(t, role)
		tx, err := g.f.rig.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		o, err := runauthority.CaptureOrigin(t.Context(), tx, g.f.a.RunID, g.f.a.AgentID, g.f.a.WorkspaceID)
		if err != nil || o.ID == "" {
			t.Fatalf("origin: %+v %v", o, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(g.router)
		t.Cleanup(server.Close)
		actions := newCrewshipActions(server.URL, runTokenSaveMaster, policy.NewResolver(g.f.rig.db), g.f.rig.db, newTestLogger())
		return g, o.ID, func(name, origin, actingFor string) error {
			_, err := actions.Do(context.Background(), pipeline.CrewshipRequest{
				Verb: "page.create", ChatOriginID: origin, ActingFor: actingFor,
				Args: map[string]any{"name": name, "panels": []any{map[string]any{"id": "p1", "schema": "status.v1", "owner": "crew/principal-crew",
					"producer": "agent/principal-agent", "sla_seconds": 30, "on_failure": map[string]any{"issue": "crew/principal-crew"}}}},
				WorkspaceID: g.f.a.WorkspaceID, CrewID: g.f.a.CrewID, RunID: "routine-run-1",
			})
			return err
		}
	}
	refused := func(t *testing.T, what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "returned 403") || !strings.Contains(err.Error(), "Ask a workspace manager or admin") {
			t.Fatalf("%s: %v, want a refusal", what, err)
		}
	}
	accepted := func(t *testing.T, g *runScopeRig, what string, err error, want string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if by := g.ruleSetBy(t); by != want {
			t.Fatalf("%s: rule set by %q, want %q", what, by, want)
		}
	}
	t.Run("person without the right", func(t *testing.T) {
		g, origin, create := setup(t, "MEMBER")
		person := "user:" + g.f.a.HumanUserID
		refused(t, "their chat asked for the routine", create("One", origin, pipeline.ActingForUnattended))
		refused(t, "they started it", create("Two", "", person))
		refused(t, "their chat's routine, started by an admin", create("Three", origin, "user:"+g.f.rig.adminID))
		refused(t, "an origin nobody recorded", create("Four", "c-unknown", pipeline.ActingForUnattended))
		refused(t, "the host cannot say", create("Five", "", ""))
		accepted(t, g, "nobody behind it", create("Six", "", pipeline.ActingForUnattended), "crew:"+g.f.a.CrewID)
	})
	t.Run("person with the right", func(t *testing.T) {
		g, origin, create := setup(t, "MANAGER")
		accepted(t, g, "their chat asked", create("One", origin, ""), g.f.a.HumanUserID)
		accepted(t, g, "they started it", create("Two", "", "user:"+g.f.a.HumanUserID), g.f.a.HumanUserID)
		// The person's standing is asked about again when the rule fires.
		var pageID string
		if err := g.f.rig.db.QueryRow(`SELECT page_id FROM page_rule_authors LIMIT 1`).Scan(&pageID); err != nil {
			t.Fatal(err)
		}
		check := func() error {
			_, err := g.f.pages.checkPageRuleFiring(t.Context(), g.f.a.WorkspaceID, pageID, func(pageRule) bool { return true })
			return err
		}
		if err := check(); err != nil {
			t.Fatalf("rule of an active manager: %v", err)
		}
		mustExec(t, g.f.rig.db, `UPDATE users SET suspended_at = datetime('now') WHERE id = ?`, g.f.a.HumanUserID)
		if check() == nil {
			t.Fatal("the rule acts for a suspended person")
		}
		refused(t, "an origin whose person is suspended", create("Three", origin, pipeline.ActingForUnattended))
	})
}

// A crew container cannot state whom it acts for.
func TestPageRuleRights_ActingForIsTheHostsToSay(t *testing.T) {
	g := startRunAs(t, "MEMBER")
	body := `{"workspace_id":"` + g.f.a.WorkspaceID + `","crew_id":"` + g.f.a.CrewID + `","agent_id":"` + g.f.a.AgentID + `","name":"Forged",
		"panels":[{"id":"p1","schema":"status.v1","owner":"crew/principal-crew","producer":"agent/principal-agent","sla_seconds":30` + agentRule + `}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/pages/save", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Internal-Token", g.crewTok)
	req.Header.Set(actingForHeader, pipeline.ActingForUnattended)
	ruleRefused(t, "forged statement", newRecorderFor(g.router.ServeHTTP, req))
}

// A failed read of the setting is not "off".
func TestPageRuleRights_UnreadableAgentAccessModesFailTheSave(t *testing.T) {
	g := startRunAs(t, "MANAGER")
	mustExec(t, g.f.rig.db, `ALTER TABLE feature_flags RENAME TO feature_flags_away`)
	ruleWantCode(t, "save", g.save(t, "Unreadable", ""), http.StatusInternalServerError)
	if n := g.pageCount(t); n != 0 {
		t.Fatalf("the failed save left %d pages", n)
	}
}

// A crew's rule needs the crew to own the page and to be allowed to save pages
// on its own, both now.
func TestPageRuleRights_CrewRuleFollowsTheCrewsPolicy(t *testing.T) {
	for name, change := range map[string][2]string{
		"autonomy lowered": {`UPDATE crews SET autonomy_level = 'guided' WHERE id = 'crew-devops'`, `UPDATE crews SET autonomy_level = 'full' WHERE id = 'crew-devops'`},
		"page moved":       {`UPDATE pages SET owner_crew_id = 'crew-lookout'`, `UPDATE pages SET owner_crew_id = 'crew-devops'`},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newRuleRig(t, rulePanels(ruleWake, ""))
			pagesExec(t, rig.h, `UPDATE crews SET autonomy_level = 'full'`)
			pagesExec(t, rig.h, `UPDATE pages SET owner_crew_id = 'crew-devops'`)
			pagesExec(t, rig.h, `UPDATE page_rule_authors SET set_by_user_id = NULL, set_by_crew_id = 'crew-devops'`)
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
