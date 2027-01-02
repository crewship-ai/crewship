package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Members see what is running, not the key it was admitted under: a key is
// filled in from the inputs.
func TestActiveRunKeyFollowsTheRunAudience(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-manual", "manual", "", "")
	rig.addRun(t, "ra-live", "call_pipeline", rig.run, "")
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET status='waiting', concurrency_key='MARK-'||id WHERE id<>'ra-live'`)
	runs := pipeline.NewRunRegistry()
	_, release, err := runs.Acquire(t.Context(), pipeline.AcquireOpts{RunID: "ra-live", WorkspaceID: rig.workspace, ConcurrencyKey: "MARK-ra-live"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	rig.router.PipelinesHandler.SetRunRegistry(runs)
	for i, group := range [][]string{runAudienceReaders, runAudienceOutsiders} {
		for _, user := range group {
			var rows []map[string]any
			rr := rig.call(user, http.MethodGet, "/pipelines/runs/active", "")
			if err := json.Unmarshal(rr.Body.Bytes(), &rows); err != nil || len(rows) != 3 {
				t.Fatalf("%s sees %d runs: %s", user, len(rows), rr.Body)
			}
			for _, row := range rows {
				id, _ := row["run_id"].(string)
				if key, want := row["concurrency_key"], i == 0 || id == "ra-manual"; (key == "MARK-"+id) != want {
					t.Errorf("%s reads the key of %s: %v, want %v", user, id, key, want)
				}
			}
		}
	}
}

// A signal puts words into the run, so it needs the right to act on it.
func TestSignalNeedsTheRunAudience(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.router.PipelinesHandler.SetSignalRegistry(pipeline.NewSignalRegistry())
	rig.addRun(t, "ra-manual", "manual", "", "")
	const noWait = "no run waiting on that event"
	for _, tc := range []struct {
		user, run string
		reaches   bool
	}{{"ra-admin", rig.run, true}, {"ra-manager", rig.run, false}, {"ra-manager", "ra-manual", true}, {"ra-manager", "unknown", false}} {
		rr := rig.call(tc.user, http.MethodPost, "/pipeline-runs/"+tc.run+"/signal", `{"event_type":"go","payload":"x"}`)
		want := http.StatusNotFound
		if tc.user == "ra-manager" && tc.run == rig.run {
			want = http.StatusForbidden
		}
		if rr.Code != want || strings.Contains(rr.Body.String(), noWait) != tc.reaches {
			t.Errorf("%s signals %s: %d %s, reaches the run: want %v", tc.user, tc.run, rr.Code, rr.Body, tc.reaches)
		}
	}
}

func TestRunChangesAndFilesNeedTheRunAudience(t *testing.T) {
	rig := newRunAudienceRig(t)
	now := time.Now().UTC()
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET started_at=?, ended_at=?, invoking_crew_id=? WHERE id=?`, now.Add(-time.Hour).Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano), rig.crew, rig.run)
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/git-diff") {
			_, _ = w.Write([]byte(`{"is_repo":true,"diff":"MARK-DIFF"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []ipcFileInfo{fi(rig.crew+"/writer/MARK-FILE.md", "MARK-FILE.md", now, false)}})
	}))
	h := newProxyHandlerForTest(t, sock)
	h.db = rig.h.db
	execOrFatal(t, rig.h.db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('ra-crew-manager',?,'ra-manager')`, rig.crew)
	rig.addRun(t, "ra-manual", "manual", "", "")
	execOrFatal(t, rig.h.db, `UPDATE pipeline_runs SET ended_at=?, invoking_crew_id=? WHERE id='ra-manual'`, now.Add(time.Hour).Format(time.RFC3339Nano), rig.crew)
	for name, serve := range map[string]http.HandlerFunc{"MARK-DIFF": h.RunGitDiff, "MARK-FILE": h.RunFiles} {
		answer := func(user, role, run string) (int, string) {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), user, rig.workspace, role)
			req.SetPathValue("runId", run)
			rr := httptest.NewRecorder()
			serve(rr, req)
			return rr.Code, rr.Body.String()
		}
		for _, run := range []string{rig.run, "ra-manual"} {
			if code, body := answer("ra-admin", "ADMIN", run); code != http.StatusOK || !strings.Contains(body, name) {
				t.Errorf("admin lost %s of %s: %d %s", name, run, code, body)
			}
		}
		if code, body := answer("ra-manager", "MANAGER", "ra-manual"); code != http.StatusOK || !strings.Contains(body, name) {
			t.Errorf("manager lost %s of a manual run: %d %s", name, code, body)
		}
		if code, body := answer("ra-manager", "MANAGER", rig.run); code != http.StatusOK || !strings.Contains(body, name) {
			t.Errorf("manager lost %s of a private run: %d %s", name, code, body)
		}
		if code, body := answer("ra-member", "MEMBER", rig.run); code != http.StatusForbidden || strings.Contains(body, name) {
			t.Errorf("member outside the chat on %s: %d %s", name, code, body)
		}
	}
}
