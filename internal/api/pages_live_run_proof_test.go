package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// mayProduceNow is agentMayProduce for a test whose reads cannot fail.
func mayProduceNow(h *PageHandler, ctx context.Context, wsID string, rec *pageRecord, agentID, panelID string) bool {
	may, err := h.agentMayProduce(ctx, wsID, rec, agentID, panelID)
	return err == nil && may
}

const livePushBody = `"panel":"p1","data":{"items":[{"name":"api","state":"ok"}]}`

func livePageBody(name string) string {
	return `"name":"` + name + `","panels":[{"id":"p1","schema":"status.v1","owner":"crew/eng-pages","producer":"agent/lead-pages","sla_seconds":30,"span":4}]`
}

// newLiveRunFixture is a page whose panel the crew's agent may write.
func newLiveRunFixture(t *testing.T) *pageProjectPersonFixture {
	t.Helper()
	f := newPageProjectPersonFixture(t)
	f.h.artifactMasterToken = projectTokenMaster
	mustExec(t, f.h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'agent',?,'produce','insider')`, f.pageID, f.agent)
	return f
}

// refusedWith sends a push, a save and a project call as f.agent and expects
// each to be refused with code.
func (f *pageProjectPersonFixture) refusedWith(t *testing.T, header, code string) {
	t.Helper()
	for name, call := range map[string]func(http.ResponseWriter, *http.Request){"push": f.h.PushDataInternal, "create": f.h.InternalSave, "project": f.h.InternalProject} {
		body := map[string]string{"push": livePushBody, "create": livePageBody("Refused " + code), "project": `"operation":"read","slug":"health"`}[name]
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"workspace_id":"`+f.ws+`","crew_id":"`+f.crew+`","agent_id":"`+f.agent+`",`+body+`}`))
		r.SetPathValue("page", "health")
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		call(w, r.WithContext(crewBoundCtx1222(f.ws, f.crew)))
		if w.Code != 403 || !strings.Contains(w.Body.String(), `"`+code+`"`) {
			t.Errorf("%s: %d %s, want %s", name, w.Code, w.Body, code)
		}
	}
	if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM page_panel_data`); n != 0 {
		t.Errorf("%d payloads stored", n)
	}
}

// A crew speaks for its own agents only, also when the other crew's agent is
// running and holds the grant.
func TestPagesPushNamesAnAgentOfTheCallingCrew(t *testing.T) {
	f := newLiveRunFixture(t)
	f.run(t, "person", "insider")
	mustExec(t, f.h.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-b',?,'B','b')`, f.ws)
	mustExec(t, f.h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('agent-b',?,'crew-b','B','agent-b')`, f.ws)
	send := func(crew, agent string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PUT", "/", strings.NewReader(`{"workspace_id":"`+f.ws+`","crew_id":"`+crew+`","agent_id":"`+agent+`",`+livePushBody+`}`))
		r.SetPathValue("page", "health")
		w := httptest.NewRecorder()
		f.h.PushDataInternal(w, r.WithContext(crewBoundCtx1222(f.ws, crew)))
		return w
	}
	if w := send("crew-b", f.agent); w.Code != 403 || !strings.Contains(w.Body.String(), "agent_not_in_crew") {
		t.Fatalf("another crew's agent: %d %s", w.Code, w.Body)
	}
	// The same while the agent moves to another crew on the way to the write.
	f.h.SetClockForTesting(pagesClockFunc(func() { mustExec(t, f.h.db, `UPDATE agents SET crew_id='crew-b' WHERE id=?`, f.agent) }))
	if w := send(f.crew, f.agent); w.Code != 403 || !strings.Contains(w.Body.String(), "agent_not_in_crew") {
		t.Fatalf("moved before the write: %d %s", w.Code, w.Body)
	}
	if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM page_panel_data`); n != 0 {
		t.Fatalf("%d payloads stored", n)
	}
}

// A crew's container may report a run, and the server records that nobody on
// the host admitted it. Such a record does not make a run live.
func TestPagesARunTheHostDidNotAdmitIsNotLive(t *testing.T) {
	f := newLiveRunFixture(t)
	for run, payload := range map[string]string{
		"reported": `{"trigger_type":"SCHEDULED","host_admitted":false}`,
		"silent":   `{"trigger_type":"SCHEDULED"}`,
		"damaged":  `{broken`,
	} {
		mustExec(t, f.h.db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,trace_id) VALUES(?,?,?,?,?,'run.started','sidecar','test',?,?)`,
			run, f.ws, f.crew, f.agent, tsformat.Format(time.Now()), payload, run)
	}
	f.refusedWith(t, "", errCodeNoLiveRun)
	f.refusedWith(t, "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(projectTokenMaster, f.ws, f.crew), f.ws, f.agent, "reported"), errCodeNoLiveRun)
	// What the orchestrator starts itself is the host's own record.
	mustExec(t, f.h.db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,trace_id) VALUES('own',?,?,?,?,'run.started','orchestrator','test','{"trigger_type":"ASSIGNMENT"}','own')`,
		f.ws, f.crew, f.agent, tsformat.Format(time.Now()))
	if w := f.containerCall(f.h.PushDataInternal, "health", "", livePushBody); w.Code != 200 {
		t.Fatalf("a run of the orchestrator: %d %s", w.Code, w.Body)
	}
}

// A token that does not belong to this crew and agent is not the same as no
// token: the agent's live run does not make up for it.
func TestPagesAForeignRunTokenIsRefused(t *testing.T) {
	f := newLiveRunFixture(t)
	f.run(t, "person", "insider")
	own := internaltoken.DeriveAgentRunKey(projectTokenMaster, f.ws, f.crew)
	for name, header := range map[string]string{
		"garbage":     "Bearer agtv2.not-a-token",
		"no scheme":   "agtv2.not-a-token",
		"other crew":  "Bearer " + internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(projectTokenMaster, f.ws, "crew-b"), f.ws, f.agent, "person"),
		"other agent": "Bearer " + internaltoken.DeriveAgentRunToken(own, f.ws, "someone-else", "person"),
	} {
		t.Run(name, func(t *testing.T) { f.refusedWith(t, header, "invalid_run_token") })
	}
	if w := f.containerCall(f.h.PushDataInternal, "health", "", livePushBody); w.Code != 200 {
		t.Fatalf("no token: %d %s", w.Code, w.Body)
	}
}

// The run may end between the check before the work and the one in the
// transaction.
func TestPagesRunEndsBetweenTheTwoChecks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler func(*PageHandler) http.HandlerFunc
		body    string
	}{
		{"push", func(h *PageHandler) http.HandlerFunc { return h.PushDataInternal }, livePushBody},
		{"create", func(h *PageHandler) http.HandlerFunc { return h.InternalSave }, livePageBody("Late")},
	} {
		for _, run := range []string{"", "person"} {
			t.Run(tc.name+" token "+run, func(t *testing.T) {
				f := newLiveRunFixture(t)
				f.run(t, "person", "insider")
				reached := false
				f.h.SetClockForTesting(pagesClockFunc(func() {
					if !reached {
						reached = true
						f.end(t, "person")
					}
				}))
				if w := f.containerCall(tc.handler(f.h), "health", run, tc.body); !reached || w.Code != 403 || !strings.Contains(w.Body.String(), errCodeNoLiveRun) {
					t.Fatalf("reached %v: %d %s", reached, w.Code, w.Body)
				}
				if n := pageAuthorityCount(t, f.h.db, `SELECT (SELECT COUNT(*) FROM page_panel_data)+(SELECT COUNT(*) FROM pages WHERE slug='late')`); n != 0 {
					t.Fatal("something was stored")
				}
			})
		}
	}
}

// The owner hears once that a panel gets data from an agent that is not
// running, and nothing about callers that may not write the panel anyway.
func TestPagesPushWithoutALiveRunTellsTheOwnerOnce(t *testing.T) {
	f := newLiveRunFixture(t)
	notices := func() int {
		return pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM inbox_items WHERE source_id LIKE 'page-push-no-live-run:%'`)
	}
	mustExec(t, f.h.db, `UPDATE page_grants SET level='read' WHERE subject_type='agent'`)
	mustExec(t, f.h.db, `UPDATE page_panels SET producer_kind='script',producer_ref='x' WHERE page_id=?`, f.pageID)
	f.containerCall(f.h.PushDataInternal, "health", "", livePushBody)
	if n := notices(); n != 0 {
		t.Fatalf("%d notices about a caller without the right", n)
	}
	mustExec(t, f.h.db, `UPDATE page_grants SET level='produce' WHERE subject_type='agent'`)
	for range 3 {
		if w := f.containerCall(f.h.PushDataInternal, "health", "", livePushBody); w.Code != 403 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if n := notices(); n != 1 {
		t.Fatalf("%d notices, want one", n)
	}
}

// A run lasts to the end recorded when it started, not to its agent's limit
// Deleting the message, or the whole chat, does not end the hold on the run
// Deleting a page, its workspace or a chat without a question is not disturbed
// An administrator's webhook works through their role only when it was issued
// A right that could not be read is a server error, and nobody is reported.
func TestPagesUnreadableRightIsNotARefusal(t *testing.T) {
	h, spy, ws, owner, pageID := newInternalPagesFixture(t, "fleet-201")
	mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('agent-writer',?,?,'Writer','writer')`, ws, pagesCrewID)
	seedScheduledRun(t, h.db, ws, pagesCrewID, "agent-writer", "run-writer")
	mustExec(t, h.db, `UPDATE page_panels SET producer_kind='script',producer_ref='cron.sh' WHERE page_id=? AND panel_id='sluzby'`, pageID)
	token := pagesWebhookToken(t, pagesWebhookCreate(t, h, ws, owner, "fleet-201", "sluzby"))
	before := len(spy.entries)
	mustExec(t, h.db, `DROP VIEW page_grant_verdicts`)
	push := func(agent string, host bool) *httptest.ResponseRecorder {
		body := pagesInternalBody(ws, "sluzby", pagesStatusData())
		body["agent_id"] = agent
		r := httptest.NewRequest("PUT", "/", strings.NewReader(mustPagesJSON(t, body)))
		r.SetPathValue("page", "fleet-201")
		if host {
			r = hostCall(r)
		} else {
			r = r.WithContext(crewBoundCtx1222(ws, pagesCrewID))
		}
		w := httptest.NewRecorder()
		h.PushDataInternal(w, r)
		return w
	}
	person := pagesRequest(t, "PUT", "/", ws, owner, "OWNER", mustPagesJSON(t, pagesStatusData()))
	person.SetPathValue("slug", "fleet-201")
	person.SetPathValue("panelId", "sluzby")
	byHand := httptest.NewRecorder()
	h.PushData(byHand, person)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"an agent": push("agent-writer", false), "a crew": push("", true), "a person": byHand,
		"a webhook":         pagesWebhookFire(t, h, token, mustPagesJSON(t, pagesStatusData())),
		"issuing a webhook": pagesWebhookCreateRaw(t, h, ws, owner, "OWNER", "fleet-201", `{"panel":"sluzby"}`),
	} {
		if w.Code != 500 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if n := pageAuthorityCount(t, h.db, `SELECT COUNT(*) FROM inbox_items`); n != 0 || len(spy.entries) != before {
		t.Errorf("%d notices and %d journal entries about a read that failed", n, len(spy.entries)-before)
	}
}

// Looking for the agent's live runs reads that agent's recent entries and the
