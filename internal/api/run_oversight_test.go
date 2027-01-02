package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

func (rig *runAudienceRig) runReads(t *testing.T, user string) []string {
	t.Helper()
	rows, err := rig.h.db.Query(`SELECT entity_type||':'||entity_id||' '||metadata FROM audit_logs WHERE user_id=? AND workspace_id=? AND action=? ORDER BY 1`, user, rig.workspace, chataudience.RunOversightAction)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// Whoever reads a run only because of their role is on record, once an hour for a
// run however they look at it, and without a word of it. Nobody is on record for a
// run they started, one of the workspace or one from their own chat.
func TestReadingARunThroughARoleIsRecorded(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-open", "manual", "", "")
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET status='failed', error_fingerprint='print' WHERE id=?`, rig.run)
	paths := []string{"/pipeline-runs/ra-open", "/pipeline-runs/" + rig.run, "/pipeline-runs/" + rig.run + "/tree", "/pipeline-runs/" + rig.run + "/logs",
		"/pipeline-runs/" + rig.run + "/executions", "/pipeline-runs/" + rig.run + "/artifacts", "/pipeline-runs?limit=100", "/pipelines/runs/errors"}
	for user, role := range map[string]string{"ra-owner": "OWNER", "ra-admin": "ADMIN", "ra-manager": "MANAGER", "author": "", "ra-participant": "", "ra-member": "", "ra-viewer": ""} {
		for _, path := range paths {
			var want string
			if role != "" && path != paths[0] {
				want = `routine_run:` + rig.run + ` {"result":"allowed","role":"` + role + `","surface":"run"}`
			}
			for range 2 {
				rig.call(user, http.MethodGet, path, "")
			}
			if got := strings.Join(rig.runReads(t, user), "\n"); got != want {
				t.Errorf("%s after GET %s on record: %q, want %q", user, path, got, want)
			}
			// Each place records by itself.
			if want != "" && path != paths[len(paths)-1] {
				execOrFatal(t, rig.h.db, `DELETE FROM audit_logs WHERE user_id=?`, user)
			}
		}
	}
	execOrFatal(t, rig.h.db, `UPDATE audit_logs SET created_at=? WHERE user_id='ra-manager'`, time.Now().UTC().Add(-2*time.Hour).Format("2006-01-02T15:04:05.000000000Z"))
	rig.call("ra-manager", http.MethodGet, "/pipeline-runs/"+rig.run, "")
	if n := len(rig.runReads(t, "ra-manager")); n != 2 {
		t.Errorf("a run read again two hours later: %d records, want 2", n)
	}
	// A manager who is refused a change has not read anything.
	execOrFatal(t, rig.h.db, `DELETE FROM audit_logs`)
	if rr := rig.call("ra-manager", http.MethodPost, "/pipelines/runs/"+rig.run+"/replay", `{}`); rr.Code != http.StatusForbidden || len(rig.runReads(t, "ra-manager")) != 0 {
		t.Errorf("refused replay: %d, on record %v", rr.Code, rig.runReads(t, "ra-manager"))
	}
}

// The entries of a routine tell a member that somebody's run was there. That is
// not reading it, so there is nothing to record and the list still comes.
func TestAListWithAForeignRunStaysReadable(t *testing.T) {
	rig := newRunAudienceRig(t)
	execOrFatal(t, rig.h.db, `INSERT INTO journal_entries(id,workspace_id,actor_id,entry_type,actor_type,summary,payload,ts)
		SELECT 'je-fact',workspace_id,'x','pipeline.run.started','orchestrator','started',json_object('pipeline_id',pipeline_id,'run_id',id),'2026-12-20T08:00:00.000000000Z' FROM pipeline_runs WHERE id=?`, rig.run)
	var slug string
	if err := rig.h.db.QueryRow(`SELECT pipeline_slug FROM pipeline_runs WHERE id=?`, rig.run).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	// Next to the foreign run there is one of the person's own.
	rig.addRun(t, "ra-own", "manual", "", "")
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET invoking_user_id='ra-member',chat_origin_id=NULL WHERE id='ra-own'`)
	execOrFatal(t, rig.h.db, `INSERT INTO journal_entries(id,workspace_id,actor_id,entry_type,actor_type,summary,payload,ts)
		SELECT 'je-own',workspace_id,'x','pipeline.run.started','orchestrator','started',json_object('pipeline_id',pipeline_id,'run_id',id),'2026-12-20T09:00:00.000000000Z' FROM pipeline_runs WHERE id='ra-own'`)
	for user, records := range map[string]int{"ra-member": 0, "ra-viewer": 0, "author": 0, "ra-manager": 1} {
		rr := rig.call(user, http.MethodGet, "/pipelines/"+slug+"/runs", "")
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "je-fact") || !strings.Contains(rr.Body.String(), "je-own") || len(rig.runReads(t, user)) != records {
			t.Errorf("%s: %d, on record %v, want %d", user, rr.Code, rig.runReads(t, user), records)
		}
	}
}

// Without the record there is no run, in a list either.
func TestARunIsNotReadWithoutARecord(t *testing.T) {
	for name, body := range map[string]string{"failed": `RAISE(ABORT,'audit unavailable')`, "dropped": `RAISE(IGNORE)`} {
		t.Run(name, func(t *testing.T) {
			rig := newRunAudienceRig(t)
			execOrFatal(t, rig.h.db, `CREATE TRIGGER no_oversight BEFORE INSERT ON audit_logs WHEN NEW.action='`+chataudience.RunOversightAction+`' BEGIN SELECT `+body+`; END`)
			for _, path := range []string{"/pipeline-runs/" + rig.run, "/pipeline-runs/" + rig.run + "/executions", "/pipeline-runs?limit=100"} {
				if rr := rig.call("ra-manager", http.MethodGet, path, ""); rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), "MARK-") {
					t.Errorf("GET %s: %d %s", path, rr.Code, fenceTrim(rr.Body.String()))
				}
				if rr := rig.call("author", http.MethodGet, path, ""); rr.Code != http.StatusOK {
					t.Errorf("author GET %s: %d", path, rr.Code)
				}
			}
		})
	}
}

// The inputs of a start that still waits are what the run will work with.
func TestReadingAQueuedRunThroughARoleIsRecorded(t *testing.T) {
	rig := newRunAudienceRig(t)
	execOrFatal(t, rig.h.db, `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,inputs_json,triggered_via,metadata_json,fire_at,status,created_at)
		SELECT 'ra-queued',workspace_id,pipeline_id,pipeline_slug,'{"note":"MARK-QUEUED"}','automation',json_object('trigger_event',json_object('id','e','open',json('false'),'chat',?)),'2099-01-01T00:00:00Z','pending','2026-01-01T00:00:00Z' FROM pipeline_runs WHERE id=?`, rig.chat, rig.run)
	for user, want := range map[string]int{"ra-manager": 1, "author": 0, "ra-member": 0} {
		rr := rig.call(user, http.MethodGet, "/pipeline-pending/ra-queued", "")
		if got := rig.runReads(t, user); len(got) != want || (want == 1 && !strings.HasPrefix(got[0], "queued_run:ra-queued ")) {
			t.Errorf("%s: %d, on record %v, want %d", user, rr.Code, got, want)
		}
		if strings.Contains(rr.Body.String(), "MARK-QUEUED") != (user != "ra-member") {
			t.Errorf("%s: %d %s", user, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
}

// queueRun puts a start with private inputs in the queue of the rig's routine.
func (rig *runAudienceRig) queueRun(t *testing.T, id, fireAt string) {
	t.Helper()
	execOrFatal(t, rig.h.db, `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,inputs_json,triggered_via,metadata_json,fire_at,status,created_at)
		SELECT ?,workspace_id,pipeline_id,pipeline_slug,'{"note":"MARK-QUEUED"}','automation',json_object('trigger_event',json_object('id','e','open',json('false'),'chat',?)),?,'pending','2026-01-01T00:00:00Z' FROM pipeline_runs WHERE id=?`, id, rig.chat, fireAt, rig.run)
}

// The calendar carries at most a thousand events. A start behind the limit is not
// in the answer, so it is not on record either, and reading it later is.
func TestTheCalendarRecordsOnlyWhatItCarries(t *testing.T) {
	rig := newRunAudienceRig(t)
	execOrFatal(t, rig.h.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1000)
		INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,triggered_via,fire_at,status,created_at)
		SELECT printf('ra-filler-%04d',i),workspace_id,pipeline_id,pipeline_slug,'manual','2099-01-01T00:00:00Z','pending','2026-01-01T00:00:00Z' FROM n,pipeline_runs WHERE pipeline_runs.id=?`, rig.run)
	rig.queueRun(t, "ra-behind", "2099-01-02T00:00:00Z")
	const window = "?from=2099-01-01T00:00:00Z&to=2099-01-03T00:00:00Z"
	records := func() (n int) {
		for _, r := range rig.runReads(t, "ra-manager") {
			if strings.HasPrefix(r, "queued_run:ra-behind ") {
				n++
			}
		}
		return n
	}
	rr := rig.call("ra-manager", http.MethodGet, "/pipelines/calendar"+window, "")
	if body := rr.Body.String(); rr.Code != http.StatusOK || !strings.Contains(body, `"truncated":true`) || strings.Contains(body, "ra-behind") || strings.Contains(body, "MARK-QUEUED") || records() != 0 {
		t.Errorf("1001 events: %d, carries it %v, on record %d times", rr.Code, strings.Contains(body, "ra-behind"), records())
	}
	execOrFatal(t, rig.h.db, `DELETE FROM pending_runs WHERE id='ra-filler-1000'`)
	// The file for calendar apps has no inputs.
	if rr := rig.call("ra-manager", http.MethodGet, "/pipelines/calendar.ics"+window, ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "ra-behind") || strings.Contains(rr.Body.String(), "MARK-QUEUED") || records() != 0 {
		t.Errorf("calendar file: %d, on record %d times", rr.Code, records())
	}
	rr = rig.call("ra-manager", http.MethodGet, "/pipelines/calendar"+window, "")
	if body := rr.Body.String(); rr.Code != http.StatusOK || strings.Contains(body, `"truncated":true`) || !strings.Contains(body, "ra-behind") || !strings.Contains(body, "MARK-QUEUED") || records() != 1 {
		t.Errorf("1000 events: %d, carries it %v, on record %d times", rr.Code, strings.Contains(body, "ra-behind"), records())
	}
}

// An answer without the run is not a read of it. A record of one would hide the
// real read for an hour.
func TestAnAnswerWithoutTheRunIsNotOnRecord(t *testing.T) {
	rig := newRunAudienceRig(t)
	run := "/pipeline-runs/" + rig.run
	nothing := func(user, method, path, body string, code int) {
		t.Helper()
		rr := rig.call(user, method, path, body)
		if got := rig.runReads(t, user); rr.Code != code || len(got) != 0 || strings.Contains(rr.Body.String(), "MARK-") {
			t.Errorf("%s %s %s: %d %s, want %d; on record %v", user, method, path, rr.Code, fenceTrim(rr.Body.String()), code, got)
		}
	}
	for _, path := range []string{"/executions?execution_id=none", "/artifacts?artifact_id=none", "/artifacts?download=none"} {
		nothing("ra-manager", http.MethodGet, run+path, "", http.StatusNotFound)
	}
	nothing("ra-manager", http.MethodGet, run+"/executions?after=x", "", http.StatusBadRequest)
	nothing("ra-manager", http.MethodGet, run+"/artifacts?after=x", "", http.StatusBadRequest)
	nothing("ra-admin", http.MethodPatch, run+"/metadata", `{}`, http.StatusBadRequest)

	// The list of active runs has nothing of a run without a key.
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET status='waiting',concurrency_key=NULL WHERE id=?`, rig.run)
	nothing("ra-manager", http.MethodGet, "/pipelines/runs/active", "", http.StatusOK)
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET concurrency_key='KEY-FROM-INPUTS' WHERE id=?`, rig.run)
	if rr := rig.call("ra-manager", http.MethodGet, "/pipelines/runs/active", ""); !strings.Contains(rr.Body.String(), "KEY-FROM-INPUTS") || len(rig.runReads(t, "ra-manager")) != 1 {
		t.Errorf("active run with a key: %d %s, on record %v", rr.Code, fenceTrim(rr.Body.String()), rig.runReads(t, "ra-manager"))
	}
	execOrFatal(t, rig.h.db, `DELETE FROM audit_logs`)

	// A queue that cannot be read hands out none of its starts.
	rig.queueRun(t, "ra-queued", "2099-01-01T00:00:00Z")
	rig.queueRun(t, "ra-broken", "2099-01-02T00:00:00Z")
	execOrFatal(t, rig.h.db, `UPDATE pending_runs SET inputs_json='broken' WHERE id='ra-broken'`)
	nothing("ra-manager", http.MethodGet, "/pipelines/pending", "", http.StatusInternalServerError)
	nothing("ra-manager", http.MethodGet, "/pipelines/calendar?from=2099-01-01T00:00:00Z&to=2099-01-03T00:00:00Z", "", http.StatusInternalServerError)
	execOrFatal(t, rig.h.db, `DELETE FROM pending_runs WHERE id='ra-broken'`)
	if rr := rig.call("ra-manager", http.MethodGet, "/pipelines/pending", ""); !strings.Contains(rr.Body.String(), "MARK-QUEUED") || len(rig.runReads(t, "ra-manager")) != 1 {
		t.Errorf("queue: %d, on record %v", rr.Code, rig.runReads(t, "ra-manager"))
	}

	// Of a group of failures the error of the newest run is shown, of the others the id.
	execOrFatal(t, rig.h.db, `DELETE FROM audit_logs`)
	rig.addRun(t, "ra-older", "automation", "", "")
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET status='failed',error_fingerprint='print',started_at='2026-01-02T00:00:00Z' WHERE id=?`, rig.run)
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET status='failed',error_fingerprint='print',started_at='2026-01-01T00:00:00Z' WHERE id='ra-older'`)
	rr := rig.call("ra-manager", http.MethodGet, "/pipelines/runs/errors", "")
	if got := rig.runReads(t, "ra-manager"); !strings.Contains(rr.Body.String(), "MARK-ERROR") || !strings.Contains(rr.Body.String(), "ra-older") || len(got) != 1 || !strings.HasPrefix(got[0], "routine_run:"+rig.run+" ") {
		t.Errorf("failures: %d %s, on record %v", rr.Code, fenceTrim(rr.Body.String()), got)
	}

	// The database fails after access was decided.
	execOrFatal(t, rig.h.db, `DELETE FROM audit_logs`)
	execOrFatal(t, rig.h.db, `ALTER TABLE pipeline_step_executions RENAME COLUMN output TO output_gone`)
	nothing("ra-manager", http.MethodGet, run+"/executions", "", http.StatusInternalServerError)
	execOrFatal(t, rig.h.db, `ALTER TABLE pipeline_step_executions RENAME COLUMN output_gone TO output`)
	if rr := rig.call("ra-manager", http.MethodGet, run+"/executions", ""); rr.Code != http.StatusOK || len(rig.runReads(t, "ra-manager")) != 1 {
		t.Errorf("reading the run after all: %d, on record %v", rr.Code, rig.runReads(t, "ra-manager"))
	}
}
