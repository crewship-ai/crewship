package api

import (
	"net/http"
	"strings"
	"testing"
)

// A change through a role whose record cannot be written does not happen. The
// caller sees an error, repeats the request, and it counts once.
func TestAChangeThatIsNotOnRecordDoesNotHappen(t *testing.T) {
	rig := newRunAudienceRig(t)
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET status='failed',error_fingerprint='print',metadata_json='{"note":"MARK-METADATA","n":1,"list":["a"]}' WHERE id=?`, rig.run)
	number := func(query string) (n int) {
		t.Helper()
		if err := rig.h.db.QueryRow(query, rig.run).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	state := func() [3]int {
		return [3]int{number(`SELECT json_extract(metadata_json,'$.n') FROM pipeline_runs WHERE id=?`),
			number(`SELECT json_array_length(metadata_json,'$.list') FROM pipeline_runs WHERE id=?`),
			number(`SELECT COUNT(*) FROM pipeline_runs WHERE replay_of=?`)}
	}
	replay, bulk, metadata := "/pipelines/runs/"+rig.run+"/replay", "/pipelines/runs/bulk_replay", "/pipeline-runs/"+rig.run+"/metadata"
	calls := []struct {
		method, path, body string
		refused            int
		after              [3]int
	}{
		{http.MethodPatch, metadata, `{"increment":{"n":1},"append":{"list":"b"}}`, http.StatusInternalServerError, [3]int{2, 2, 0}},
		{http.MethodPost, replay, `{}`, http.StatusInternalServerError, [3]int{2, 2, 1}},
		{http.MethodPost, bulk, `{"run_ids":["` + rig.run + `"]}`, http.StatusOK, [3]int{2, 2, 2}},
	}
	before := [3]int{1, 1, 0}
	for _, c := range calls {
		execOrFatal(t, rig.h.db, `DELETE FROM audit_logs`)
		// Only the record of the read fails.
		execOrFatal(t, rig.h.db, `CREATE TRIGGER no_record BEFORE INSERT ON audit_logs WHEN NEW.action='run.oversight_read' BEGIN SELECT RAISE(ABORT,'no record'); END`)
		rr := rig.call("ra-admin", c.method, c.path, c.body)
		if body := rr.Body.String(); rr.Code != c.refused || state() != before || strings.Contains(body, "MARK-") || strings.Contains(body, "unused") || strings.Contains(body, "new_run_id") {
			t.Errorf("%s %s without a record: %d %s, state %v, want %v", c.method, c.path, rr.Code, body, state(), before)
		}
		if c.path != metadata && !strings.Contains(rr.Body.String(), "nothing was started") {
			t.Errorf("%s does not say that nothing was started: %s", c.path, rr.Body)
		}
		execOrFatal(t, rig.h.db, `DROP TRIGGER no_record`)
		rr = rig.call("ra-admin", c.method, c.path, c.body)
		if rr.Code != http.StatusOK || state() != c.after || len(rig.runReads(t, "ra-admin")) != 1 {
			t.Errorf("%s %s again: %d %s, state %v, want %v; on record %v", c.method, c.path, rr.Code, rr.Body, state(), c.after, rig.runReads(t, "ra-admin"))
		}
		before = c.after
	}

	// Asking to repeat a run is recorded as that, each time and also when the start
	// is refused, and does not stand for reading it.
	execOrFatal(t, rig.h.db, `DELETE FROM audit_logs`)
	for range 2 {
		if rr := rig.call("ra-admin", http.MethodPost, replay, `{"pinned_version":99}`); rr.Code != http.StatusConflict {
			t.Errorf("replay of a version that is gone: %d %s", rr.Code, rr.Body)
		}
	}
	rig.call("ra-admin", http.MethodGet, "/pipeline-runs/"+rig.run, "")
	asked := `routine_run:` + rig.run + ` {"result":"requested","role":"ADMIN","surface":"run_replay"}`
	read := `routine_run:` + rig.run + ` {"result":"allowed","role":"ADMIN","surface":"run"}`
	if got, want := strings.Join(rig.runReads(t, "ra-admin"), "\n"), read+"\n"+asked+"\n"+asked; got != want {
		t.Errorf("on record:\n%s\nwant:\n%s", got, want)
	}

	// A record somebody else's request left, even one with a later time, does not
	// stand for this one. The database takes the new record without an error and
	// keeps nothing, so only counting tells.
	execOrFatal(t, rig.h.db, `DELETE FROM audit_logs WHERE metadata NOT LIKE '%run_replay%'`)
	execOrFatal(t, rig.h.db, `UPDATE audit_logs SET created_at='2099-01-01T00:00:00.000Z'`)
	execOrFatal(t, rig.h.db, `CREATE TRIGGER no_record BEFORE INSERT ON audit_logs WHEN NEW.action='run.oversight_read' BEGIN SELECT RAISE(IGNORE); END`)
	started := state()
	for path, body := range map[string]string{replay: `{}`, bulk: `{"run_ids":["` + rig.run + `"]}`} {
		if rr := rig.call("ra-admin", http.MethodPost, path, body); state() != started || !strings.Contains(rr.Body.String(), "nothing was started") {
			t.Errorf("%s on another request's record: %d %s, state %v, want %v", path, rr.Code, rr.Body, state(), started)
		}
	}
	execOrFatal(t, rig.h.db, `DROP TRIGGER no_record`)
	if rr := rig.call("ra-admin", http.MethodPost, replay, `{}`); rr.Code != http.StatusOK || len(rig.runReads(t, "ra-admin")) != 3 {
		t.Errorf("beside a later record: %d %s, on record %v", rr.Code, rr.Body, rig.runReads(t, "ra-admin"))
	}

	// Whoever's own chat it is needs no record.
	execOrFatal(t, rig.h.db, `CREATE TRIGGER no_record BEFORE INSERT ON audit_logs WHEN NEW.action='run.oversight_read' BEGIN SELECT RAISE(ABORT,'no record'); END`)
	if rr := rig.call("author", http.MethodPatch, metadata, `{"increment":{"n":1}}`); rr.Code != http.StatusOK || state()[0] != 3 {
		t.Errorf("the author's own change: %d %s, state %v", rr.Code, rr.Body, state())
	}
}
