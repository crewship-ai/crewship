package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// hostCall marks a request as the host's own (the routine dispatcher), which
// authenticates with the token no crew container ever holds.
func hostCall(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxInternalTokenMaster, true))
}

// seedScheduledRun starts a run of the agent that no person asked for.
func seedScheduledRun(t *testing.T, db *sql.DB, ws, crew, agent, run string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,trace_id) VALUES(?,?,?,?,?,'run.started','system','test','{"trigger_type":"SCHEDULED","host_admitted":true}',?)`,
		run+":run.started", ws, crew, agent, tsformat.Format(time.Now()), run)
}

// containerCall sends one call the way a crew's sidecar does; run is the run
// its token names, or empty for a sidecar that sends none.
func (f *pageProjectPersonFixture) containerCall(handler http.HandlerFunc, page, run, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"workspace_id":"`+f.ws+`","crew_id":"`+f.crew+`","agent_id":"`+f.agent+`",`+body+`}`))
	r.SetPathValue("page", page)
	if run != "" {
		r.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(projectTokenMaster, f.ws, f.crew), f.ws, f.agent, run))
	}
	w := httptest.NewRecorder()
	handler(w, r.WithContext(crewBoundCtx1222(f.ws, f.crew)))
	return w
}

// Everything an agent does with Pages belongs to one of its runs. Once the run
// is over nothing of it is accepted, whoever started it; a scheduled run works
// with the crew's own authority.
func TestPagesAgentCallsNeedALiveRun(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.h.artifactMasterToken = projectTokenMaster
	mustExec(t, f.h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'agent',?,'produce','insider')`, f.pageID, f.agent)
	routes := []struct {
		name string
		ok   int
		call func(run string) *httptest.ResponseRecorder
	}{
		{"read the source", 200, func(run string) *httptest.ResponseRecorder {
			return f.containerCall(f.h.InternalProject, "", run, `"operation":"read","slug":"health"`)
		}},
		{"save the source", 200, func(run string) *httptest.ResponseRecorder {
			var revision string
			if err := f.h.db.QueryRow(`SELECT CAST(revision AS TEXT) FROM page_project_drafts WHERE page_id=?`, f.pageID).Scan(&revision); err != nil {
				t.Fatal(err)
			}
			return f.containerCall(f.h.InternalProject, "", run, `"operation":"save","slug":"health","expected_revision":`+revision+`,"files":[{"path":"src/notes.txt","encoding":"utf8","content":"`+revision+`"}]`)
		}},
		{"push a panel", 200, func(run string) *httptest.ResponseRecorder {
			mustExec(t, f.h.db, `DELETE FROM page_panel_data`)
			return f.containerCall(f.h.PushDataInternal, "health", run, `"panel":"p1","data":{"items":[{"name":"api","state":"ok"}]}`)
		}},
		{"create a page", 201, func(run string) *httptest.ResponseRecorder {
			mustExec(t, f.h.db, `DELETE FROM pages WHERE slug='another'`)
			return f.containerCall(f.h.InternalSave, "", run, `"name":"Another","panels":[{"id":"p1","schema":"status.v1","owner":"crew/eng-pages","producer":"agent/lead-pages","sla_seconds":30,"span":4}]`)
		}},
	}
	expect := func(when, run string, allowed bool) {
		t.Helper()
		for _, route := range routes {
			w := route.call(run)
			if allowed && w.Code != route.ok {
				t.Errorf("%s, %s: %d %s", when, route.name, w.Code, w.Body)
			}
			if !allowed && (w.Code != 403 || !strings.Contains(w.Body.String(), "no_live_run")) {
				t.Errorf("%s, %s: %d %s, want the refusal of a call without a live run", when, route.name, w.Code, w.Body)
			}
		}
	}
	expect("no run", "", false)
	f.run(t, "person", "insider")
	expect("a person's run", "", true)
	expect("a person's run, named", "person", true)
	f.end(t, "person")
	expect("after the person's run ended", "", false)
	expect("after the person's run ended, named", "person", false)
	f.run(t, "nightly", "")
	expect("a scheduled run", "", true)
	expect("a scheduled run, named", "nightly", true)
	expect("the ended run beside a scheduled one", "person", false)
	f.end(t, "nightly")
	expect("after the scheduled run ended", "nightly", false)
}

// A run nobody can be named for is not proof of a run without a person: only a
// start the host itself recorded for a schedule, a webhook or a routine is.
func TestPageProjectUnattendedRunIsProven(t *testing.T) {
	for name, payload := range map[string]map[string]any{
		"a chat run without its person":    {"trigger_type": "USER", "host_admitted": true},
		"a schedule the host did not send": {"trigger_type": "SCHEDULED"},
		"a schedule whose person is lost":  {"trigger_type": "SCHEDULED", "host_admitted": true, "requester_authority_missing": true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPageProjectPersonFixture(t)
			f.journal(t, "r1", "run.started", payload)
			if w := f.call("read", "health", 0); w.Code != 403 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}

// The run may end while a call is on its way; the write asks again.
func TestPageProjectRunEndsBeforeTheWrite(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.run(t, "nightly", "")
	actor := &projectAgent{WorkspaceID: f.ws, CrewID: f.crew, AgentID: f.agent, OwnerCrewID: f.crew}
	var err error
	if actor.runs, err = f.h.projectAgentRuns(t.Context(), f.ws, f.agent, ""); err != nil {
		t.Fatal(err)
	}
	rec, err := f.h.loadPage(t.Context(), f.ws, "health")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.h.projectAgentMay(t.Context(), actor, rec); err != nil || !ok {
		t.Fatalf("while it runs: %v %v", ok, err)
	}
	f.end(t, "nightly")
	if ok, err := f.h.projectAgentMay(t.Context(), actor, rec); err != nil || ok {
		t.Fatalf("after it ended: %v %v", ok, err)
	}
}

// A crew's container does not speak for a routine: only the host names the
// routine run a push comes from.
func TestPagesInternalPush_ContainerCannotNameARoutineRun(t *testing.T) {
	h, _, ws, _, _ := newInternalPagesFixture(t, "fleet-201")
	mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('agent-writer',?,?,'Writer','writer')`, ws, pagesCrewID)
	seedScheduledRun(t, h.db, ws, pagesCrewID, "agent-writer", "run-writer")
	body := pagesInternalBody(ws, "sluzby", pagesStatusData())
	body["agent_id"] = "agent-writer"
	r := httptest.NewRequest("PUT", "/", strings.NewReader(mustPagesJSON(t, body)))
	r.SetPathValue("page", "fleet-201")
	w := httptest.NewRecorder()
	h.PushDataInternal(w, r.WithContext(crewBoundCtx1222(ws, pagesCrewID)))
	if w.Code != 403 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// pagesClockFunc runs a change at the moment a push reads the clock: after its
// first access check, before its write transaction.
type pagesClockFunc func()

func (c pagesClockFunc) Now() time.Time {
	c()
	return time.Date(2026, 8, 12, 9, 14, 22, 0, time.UTC)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// What a push needs may be taken away while it is on its way. Nothing is
// stored then, on any of the three doors.
func TestPagesPushRightWithdrawnBeforeTheWrite(t *testing.T) {
	for _, change := range []struct {
		name, sql string
		want      int
	}{
		{"nothing", `UPDATE pages SET name=name`, 200},
		{"the grant is withdrawn", `DELETE FROM page_grants`, 403},
		{"the people who gave and hold it are suspended", `UPDATE users SET suspended_at='2026-08-12T09:14:22Z'`, 403},
		{"the panel holds other data", `UPDATE page_panels SET schema='metric.v1' WHERE panel_id='sluzby'`, 409},
		{"the panel is gone", `DELETE FROM page_panels WHERE panel_id='sluzby'`, 409},
	} {
		t.Run(change.name, func(t *testing.T) {
			setup := func(t *testing.T, subject, id string) (*PageHandler, string) {
				h, _, ws, owner, pageID := newInternalPagesFixture(t, "fleet-201")
				pagesSeedUser(t, h, ws, "pusher", "pusher@example.com", "ADMIN")
				mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('agent-writer',?,?,'Writer','writer')`, ws, pagesCrewID)
				mustExec(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,?,?,'produce',?)`, pageID, subject, id, owner)
				return h, ws
			}
			check := func(t *testing.T, h *PageHandler, w *httptest.ResponseRecorder, gone int) {
				t.Helper()
				want := change.want
				if gone != 0 && change.name == "the panel is gone" {
					want = gone
				}
				if w.Code != want {
					t.Errorf("%d %s, want %d", w.Code, w.Body, want)
				}
				if n := pageAuthorityCount(t, h.db, `SELECT COUNT(*) FROM page_panel_data`); (n == 1) != (want == 200) {
					t.Errorf("%d payloads stored", n)
				}
			}
			t.Run("a person", func(t *testing.T) {
				h, ws := setup(t, "user", "pusher")
				sent, payload := false, strings.NewReader(mustPagesJSON(t, pagesStatusData()))
				r := pagesRequest(t, "PUT", "/", ws, "pusher", "ADMIN", "")
				r.Body = io.NopCloser(readerFunc(func(p []byte) (int, error) {
					if !sent {
						sent = true
						mustExec(t, h.db, change.sql)
					}
					return payload.Read(p)
				}))
				r.SetPathValue("slug", "fleet-201")
				r.SetPathValue("panelId", "sluzby")
				w := httptest.NewRecorder()
				h.PushData(w, r)
				check(t, h, w, 0)
			})
			t.Run("an agent", func(t *testing.T) {
				h, ws := setup(t, "agent", "agent-writer")
				seedScheduledRun(t, h.db, ws, pagesCrewID, "agent-writer", "run-writer")
				h.SetClockForTesting(pagesClockFunc(func() { mustExec(t, h.db, change.sql) }))
				body := pagesInternalBody(ws, "sluzby", pagesStatusData())
				body["agent_id"] = "agent-writer"
				r := httptest.NewRequest("PUT", "/", strings.NewReader(mustPagesJSON(t, body)))
				r.SetPathValue("page", "fleet-201")
				w := httptest.NewRecorder()
				h.PushDataInternal(w, r.WithContext(crewBoundCtx1222(ws, pagesCrewID)))
				check(t, h, w, 0)
			})
			t.Run("a webhook", func(t *testing.T) {
				h, ws := setup(t, "user", "pusher")
				minted := pagesWebhookCreateRaw(t, h, ws, "pusher", "ADMIN", "fleet-201", `{"panel":"sluzby","name":"cron"}`)
				var created map[string]any
				if err := json.Unmarshal(minted.Body.Bytes(), &created); err != nil {
					t.Fatal(err)
				}
				token := pagesWebhookToken(t, created)
				h.SetClockForTesting(pagesClockFunc(func() { mustExec(t, h.db, change.sql) }))
				r := httptest.NewRequest("POST", "/", strings.NewReader(mustPagesJSON(t, pagesStatusData())))
				r.SetPathValue("token", token)
				w := httptest.NewRecorder()
				h.FireWebhook(w, r)
				check(t, h, w, 404)
			})
		})
	}
}
