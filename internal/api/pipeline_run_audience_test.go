package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

type runAudienceRig struct {
	chatIssueFixture
	router *Router
	run    string
	tokens map[string]string
}

// newRunAudienceRig is a routine run an agent started from a chat, with a
// marker in every field that holds content.
func newRunAudienceRig(t *testing.T) *runAudienceRig {
	t.Helper()
	f, run := startRoutineFromPrivateChat(t, "MARK-INPUT", "unused")
	db := f.h.db
	rig := &runAudienceRig{chatIssueFixture: f, run: run, tokens: map[string]string{}}
	for user, role := range map[string]string{"ra-owner": "OWNER", "ra-admin": "ADMIN", "ra-manager": "MANAGER", "ra-participant": "MEMBER", "ra-member": "MEMBER", "ra-viewer": "VIEWER"} {
		rig.tokens[user] = seedRoleMemberToken(t, db, f.workspace, user, role, strings.ReplaceAll(user, "-", "")+"runaudience0000000000000")
	}
	rig.tokens["author"] = mintTokenFor(t, db, f.user, "authorrunaudience00000000000000")
	for _, q := range []string{
		`UPDATE pipeline_runs SET output='MARK-OUTPUT', error_message='MARK-ERROR', metadata_json='{"note":"MARK-METADATA"}' WHERE id='` + run + `'`,
		`UPDATE pipeline_run_step_outputs SET output='MARK-STEP' WHERE run_id='` + run + `'`,
		`INSERT INTO pipeline_step_executions(id,run_id,step_id,execution_path,attempt,kind,status,started_at,output,error)
			VALUES('ra-execution','` + run + `','extra','extra',1,'agent_run','completed','2026-01-01T00:00:00Z','MARK-EXECUTION','MARK-EXECUTION-ERROR')`,
		`INSERT INTO pipeline_run_artifacts(id,run_id,step_execution_id,kind,label,state,content,created_at)
			VALUES('ra-artifact','` + run + `','ra-execution','text','MARK-ARTIFACT','available','MARK-CONTENT','2026-01-01T00:00:00Z')`,
	} {
		execOrFatal(t, db, q)
	}
	router, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	router.PipelinesHandler.SetRunStore(pipeline.NewRunStore(db))
	router.PipelinesHandler.SetRunner(&stubRunner{output: "unused"})
	rig.router = router
	return rig
}

// share makes the author a plain member and the chat a group chat with one
// participant. It ends the authority the run started under, so a replay of the
// run is refused from here on.
func (rig *runAudienceRig) share(t *testing.T) {
	t.Helper()
	execOrFatal(t, rig.h.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id=?`, rig.user)
	execOrFatal(t, rig.h.db, `UPDATE chats SET visibility='group' WHERE id=?`, rig.chat)
	execOrFatal(t, rig.h.db, `INSERT INTO chat_participants(chat_id,user_id,role) VALUES(?,'ra-participant','member')`, rig.chat)
}

func (rig *runAudienceRig) call(user, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/workspaces/"+rig.workspace+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+rig.tokens[user])
	rr := httptest.NewRecorder()
	rig.router.ServeHTTP(rr, req)
	return rr
}

// addRun stores a run that carries the chat origin of the rig's run. A person
// starts a manual one and a schedule that exists a planned one.
func (rig *runAudienceRig) addRun(t *testing.T, id, via, by, replayOf string) {
	t.Helper()
	starter := ""
	if via == "manual" && replayOf == "" {
		starter = "ra-owner"
	}
	if via == "schedule" {
		execOrFatal(t, rig.h.db, `INSERT OR IGNORE INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr)
			SELECT ?,workspace_id,'Plan',pipeline_id,'0 1 * * *' FROM pipeline_runs WHERE id=?`, by, rig.run)
	}
	execOrFatal(t, rig.h.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,step_outputs_json,
			cost_usd,duration_ms,triggered_via,triggered_by_id,is_replay,replay_of,inputs_json,created_at,updated_at,chat_origin_id,invoking_user_id)
		SELECT ?,workspace_id,pipeline_id,pipeline_slug,'completed',mode,started_at,'{}',0,0,?,NULLIF(?,''),?<>'',NULLIF(?,''),inputs_json,created_at,updated_at,chat_origin_id,NULLIF(?,'')
		FROM pipeline_runs WHERE id=?`, id, via, by, replayOf, replayOf, starter, rig.run)
}

var (
	runAudienceReaders   = []string{"author", "ra-participant", "ra-owner", "ra-admin", "ra-manager"}
	runAudienceOutsiders = []string{"ra-member", "ra-viewer"}
)

func TestRunContentFollowsTheChatItStartedFrom(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	for _, tc := range []struct {
		path  string
		marks []string
	}{
		{"", []string{"MARK-INPUT", "MARK-OUTPUT", "MARK-ERROR", "MARK-METADATA", "MARK-STEP"}},
		{"/tree", []string{rig.run}},
		{"/executions", []string{"MARK-EXECUTION-ERROR"}},
		{"/executions?execution_id=ra-execution", []string{"MARK-EXECUTION"}},
		{"/artifacts", []string{"MARK-ARTIFACT"}},
		{"/artifacts?artifact_id=ra-artifact", []string{"MARK-CONTENT"}},
	} {
		path := "/pipeline-runs/" + rig.run + tc.path
		for _, user := range runAudienceReaders {
			rr := rig.call(user, http.MethodGet, path, "")
			for _, mark := range tc.marks {
				if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), mark) {
					t.Errorf("%s lost %s on %q: %d %s", user, mark, tc.path, rr.Code, fenceTrim(rr.Body.String()))
				}
			}
		}
		for _, user := range runAudienceOutsiders {
			rr := rig.call(user, http.MethodGet, path, "")
			var seen []string
			for _, mark := range tc.marks {
				if strings.Contains(rr.Body.String(), mark) {
					seen = append(seen, mark)
				}
			}
			if len(seen) > 0 || rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), runWithheldText) {
				t.Errorf("%s on %q: %d sees %v, want the reason only", user, tc.path, rr.Code, seen)
			}
		}
	}

	// Once the chat is gone nobody can prove having been in it, not even the one
	// who asked for the run. Roles read it as before.
	execOrFatal(t, rig.h.db, `DELETE FROM chats WHERE id=?`, rig.chat)
	for user, want := range map[string]int{"ra-owner": 200, "ra-admin": 200, "author": 403, "ra-participant": 403, "ra-manager": 200, "ra-member": 403} {
		if rr := rig.call(user, http.MethodGet, "/pipeline-runs/"+rig.run, ""); rr.Code != want {
			t.Errorf("%s after the chat was deleted: %d, want %d", user, rr.Code, want)
		}
	}
}

func TestRunAudienceFollowsHowTheRunStarted(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	private := map[string][3]string{
		"nested":            {"call_pipeline", rig.run, ""},
		"nested twice":      {"call_pipeline", "ra-nested", ""},
		"replay":            {"manual", rig.run, rig.run},
		"started from chat": {"call_pipeline", "", ""},
	}
	// Nothing says where these started, so only a role reads them.
	unknown := map[string][3]string{
		"replay, run gone":         {"manual", "gone", "gone"},
		"nested, run gone":         {"call_pipeline", "gone", ""},
		"automation without event": {"automation", "some-automation", ""},
		"issue that is gone":       {"issue", "ENG-1", ""},
	}
	// These carry the same chat origin, taken over from the routine.
	open := map[string][3]string{
		"manual":             {"manual", "", ""},
		"schedule":           {"schedule", "some-schedule", ""},
		"webhook":            {"webhook", "some-webhook", ""},
		"nested in schedule": {"call_pipeline", "ra-schedule", ""},
		"replay of schedule": {"manual", "ra-schedule", "ra-schedule"},
	}
	rig.addRun(t, "ra-nested", "call_pipeline", rig.run, "")
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	n := 0
	for _, group := range []struct {
		runs    map[string][3]string
		readers []string
		outside int
	}{{private, runAudienceReaders, http.StatusForbidden}, {unknown, []string{"ra-owner", "ra-admin", "ra-manager"}, http.StatusForbidden}, {open, runAudienceReaders, http.StatusOK}} {
		for name, run := range group.runs {
			n++
			id := fmt.Sprintf("ra-run-%d", n)
			rig.addRun(t, id, run[0], run[1], run[2])
			for _, user := range group.readers {
				if rr := rig.call(user, http.MethodGet, "/pipeline-runs/"+id, ""); rr.Code != http.StatusOK {
					t.Errorf("%s: %s lost the run: %d", name, user, rr.Code)
				}
			}
			for _, user := range runAudienceOutsiders {
				if rr := rig.call(user, http.MethodGet, "/pipeline-runs/"+id, ""); rr.Code != group.outside {
					t.Errorf("%s: %s gets %d, want %d", name, user, rr.Code, group.outside)
				}
			}
		}
	}
}

// Replaying answers with the outputs and stores the inputs again. A manager reads
// a run from somebody else's chat and does not act on it.
func TestRunReplayAndMetadataNeedTheRunAudience(t *testing.T) {
	rig := newRunAudienceRig(t)
	replay := "/pipelines/runs/" + rig.run + "/replay"
	metadata := "/pipeline-runs/" + rig.run + "/metadata"
	for _, user := range []string{"ra-owner", "ra-admin"} {
		if rr := rig.call(user, http.MethodPost, replay, `{}`); rr.Code != http.StatusOK {
			t.Errorf("%s replay: %d %s", user, rr.Code, fenceTrim(rr.Body.String()))
		}
		if rr := rig.call(user, http.MethodPatch, metadata, `{"set":{"seen":true}}`); rr.Code != http.StatusOK {
			t.Errorf("%s metadata: %d %s", user, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
	if rr := rig.call("ra-manager", http.MethodPost, replay, `{}`); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "not repeat or change it") {
		t.Errorf("manager outside the chat replayed the run: %d %s", rr.Code, fenceTrim(rr.Body.String()))
	}
	if rr := rig.call("ra-manager", http.MethodPatch, metadata, `{"set":{"seen":true}}`); rr.Code != http.StatusForbidden {
		t.Errorf("manager outside the chat changed the metadata: %d %s", rr.Code, fenceTrim(rr.Body.String()))
	}
	rig.addRun(t, "ra-manual", "manual", "", "")
	if rr := rig.call("ra-manager", http.MethodPost, "/pipelines/runs/ra-manual/replay", `{}`); rr.Code != http.StatusOK {
		t.Errorf("manager replay of a manual run: %d %s", rr.Code, fenceTrim(rr.Body.String()))
	}
}
