package api

import (
	"net/http"
	"strings"
	"testing"
)

// The change set of a run holds the crew's file contents, so it opens to the
// people who reach the crew, as the crew's own diff and the run's files do, and
// only when they may read the run itself. Everyone else is answered before
// crewshipd is asked.
func TestRunChangesReachOnlyThePeopleOfTheCrew(t *testing.T) {
	h := newFileRouteHarness(t)
	for _, u := range []struct{ id, role, mode string }{{"u-admin", "ADMIN", "trusted"}, {"u-limited", "MEMBER", "restricted"}} {
		execOrFatal(t, h.db, `INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`, u.id, u.id+"@x", u.id)
		execOrFatal(t, h.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES (?, ?, ?, ?, ?)`, "m-"+u.id, h.ws, u.id, u.role, u.mode)
	}
	seedRunsPipeline(t, h.db, h.ws, "pl-invoked", "invoked")
	seedRunsPipeline(t, h.db, h.ws, "pl-authored", "authored")
	execOrFatal(t, h.db, `UPDATE pipelines SET author_crew_id = ? WHERE id = 'pl-authored'`, h.crew)
	execOrFatal(t, h.db, `INSERT INTO chats (id, agent_id, workspace_id, created_by, visibility) VALUES ('chat-origin', ?, ?, ?, 'private')`, h.agent, h.ws, h.owner)
	execOrFatal(t, h.db, `INSERT INTO execution_origins (id, workspace_id, root_run_id, chat_id, trigger_message_id, human_authority, created_at)
		VALUES ('origin-chat', ?, 'root', 'chat-origin', 'message', '{}', '2026-01-01T00:00:00Z')`, h.ws)
	// A person starts a manual run. Without that nobody knows whose text it has.
	run := func(id, pipeline, crew, via, origin string) {
		t.Helper()
		person := ""
		if via == "manual" {
			person = h.owner
		}
		execOrFatal(t, h.db, `INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, mode, started_at, invoking_crew_id,
				step_outputs_json, cost_usd, duration_ms, triggered_via, inputs_json, created_at, updated_at, chat_origin_id, invoking_user_id)
			VALUES (?, ?, ?, 'run', 'completed', 'run', '2026-01-01T00:00:00Z', ?, '{}', 0, 0, ?, '{}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', NULLIF(?, ''), NULLIF(?, ''))`,
			id, h.ws, pipeline, crew, via, origin, person)
	}
	run("run-invoked", "pl-invoked", h.crew, "manual", "")
	run("run-authored", "pl-authored", "", "manual", "")
	run("run-from-chat", "pl-invoked", h.crew, "call_pipeline", "origin-chat")
	run("run-unknown", "pl-invoked", h.crew, "", "")
	path := func(run string) string { return "/api/v1/workspaces/" + h.ws + "/pipeline-runs/" + run + "/changes" }

	for _, id := range []string{"run-invoked", "run-authored"} {
		for _, user := range []string{h.owner, "u-admin", "u-member", "u-viewer"} {
			if rr, n := h.call(user, http.MethodGet, path(id), ""); rr.Code != http.StatusOK || n != 1 || !strings.Contains(rr.Body.String(), `"status":"ok"`) {
				t.Errorf("%s reads %s: %d (%d reached) %s", user, id, rr.Code, n, rr.Body.String())
			}
		}
		for _, user := range []string{"u-out", "u-vguest"} {
			if rr, n := h.call(user, http.MethodGet, path(id), ""); rr.Code != http.StatusOK || n != 0 || strings.TrimSpace(rr.Body.String()) != `{"is_repo":false}` {
				t.Errorf("%s outside the crew on %s: %d (%d reached) %s", user, id, rr.Code, n, rr.Body.String())
			}
		}
		if rr, n := h.call("u-limited", http.MethodGet, path(id), ""); rr.Code != http.StatusNotFound || n != 0 {
			t.Errorf("limited access on %s: %d (%d reached) %s", id, rr.Code, n, rr.Body.String())
		}
	}

	// Belonging to the crew does not open a run its detail refuses.
	for user, want := range map[string]int{h.owner: http.StatusOK, "u-member": http.StatusForbidden, "u-viewer": http.StatusForbidden} {
		for _, id := range []string{"run-from-chat", "run-unknown"} {
			detail, _ := h.call(user, http.MethodGet, strings.TrimSuffix(path(id), "/changes"), "")
			rr, n := h.call(user, http.MethodGet, path(id), "")
			if detail.Code != want || rr.Code != want || (want != http.StatusOK && (n != 0 || !strings.Contains(rr.Body.String(), runWithheldText))) {
				t.Errorf("%s on %s: detail %d, changes %d (%d reached), want %d", user, id, detail.Code, rr.Code, n, want)
			}
		}
	}

	// A member finds every run in the journal without its text, so the refusal says
	// why. A guest does not learn that there is one, no more than of a run that
	// does not exist or belongs elsewhere.
	execOrFatal(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws-elsewhere','Elsewhere','elsewhere')`)
	execOrFatal(t, h.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pl-elsewhere','ws-elsewhere','run','run','{}','h')`)
	execOrFatal(t, h.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at) VALUES('run-elsewhere','ws-elsewhere','pl-elsewhere','run','completed','run','2026-01-01T00:00:00Z')`)
	for _, ask := range [][2]string{{"u-limited", "run-from-chat"}, {"u-limited", "run-missing"}, {"u-member", "run-missing"}, {"u-member", "run-elsewhere"}} {
		if rr, n := h.call(ask[0], http.MethodGet, strings.TrimSuffix(path(ask[1]), "/changes"), ""); rr.Code != http.StatusNotFound || n != 0 || strings.Contains(rr.Body.String(), "access to the content") {
			t.Errorf("%s asks for %s: %d %s", ask[0], ask[1], rr.Code, rr.Body.String())
		}
	}

	// A membership that cannot be checked is refused.
	execOrFatal(t, h.db, `ALTER TABLE crew_members RENAME TO crew_members_gone`)
	if rr, n := h.call("u-member", http.MethodGet, path("run-invoked"), ""); rr.Code != http.StatusInternalServerError || n != 0 {
		t.Errorf("unreadable membership: %d (%d reached) %s", rr.Code, n, rr.Body.String())
	}
}
