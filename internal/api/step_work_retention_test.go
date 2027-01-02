package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Retention deletes a run and with it the only link from the work of its steps
// to who may read it. Work of an ordinary run stays with the workspace.
func TestStepWorkKeepsItsAudienceAfterRetention(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	rig.addRun(t, "ra-called", "call_pipeline", "ra-schedule", "")
	rig.addRun(t, "ra-recent", "schedule", "some-schedule", "")
	work := map[string]string{"private": rig.run, "open": "ra-schedule", "called": "ra-called", "kept": "ra-recent"}
	db := rig.h.db
	for id, run := range work {
		seedStepWork(t, rig, id, run)
		// The end of handed work and of a run names neither the chat nor its origin.
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,'sw-worker','assignment.failed','orchestrator','failed',json_object('error_message',?),json_object('assignment_id',?))`,
			"je-end-"+id, rig.workspace, rig.crew, "zebra-"+id+"-end", "as-"+id)
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES(?,?,?,'sw-worker',?,'run.started','orchestrator','started',json_object('chat_id',?))`,
			"je-start-"+id, rig.workspace, rig.crew, "trace-"+id, "chat-"+id)
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES(?,?,?,'sw-worker',?,'run.failed','sidecar','run failed',json_object('error_message',?))`,
			"je-error-"+id, rig.workspace, rig.crew, "trace-"+id, "zebra-"+id+"-error")
	}
	execOrFatal(t, db, `UPDATE pipeline_runs SET status='completed', started_at='2020-01-02T00:00:00.000000000Z' WHERE id IN (?,'ra-called')`, rig.run)
	execOrFatal(t, db, `UPDATE pipeline_runs SET started_at='2020-01-01T00:00:00.000000000Z' WHERE id='ra-schedule'`)
	execOrFatal(t, db, `UPDATE pipeline_runs SET started_at='2099-01-01T00:00:00.000000000Z' WHERE id='ra-recent'`)
	// The caller goes one sweep after the run it called.
	for _, want := range []int{2, 1, 0} {
		if n, err := pipeline.SweepRunRetention(t.Context(), db, nil, rig.workspace, 90, 0); err != nil || n != want {
			t.Fatalf("retention deleted %d runs, %v; want %d", n, err, want)
		}
	}
	var step string
	if err := db.QueryRow(`SELECT COALESCE(pipeline_step_id,'') FROM chats WHERE id='chat-kept'`).Scan(&step); err != nil || step != "step" {
		t.Errorf("the chat of a run that stays lost its step: %q %v", step, err)
	}
	qh := NewQueryHandler(db, nil, nil, hybridTestMaster, newTestLogger())
	ah := &AssignmentHandler{db: db, logger: newTestLogger()}
	for user, role := range map[string]string{"ra-owner": "OWNER", "ra-admin": "ADMIN", "ra-manager": "MANAGER", "ra-member": "MEMBER", "ra-viewer": "VIEWER"} {
		for where, serve := range map[string]http.HandlerFunc{"assignments": ah.List, "peer conversations": qh.ListPeerConversations, "standup": qh.Standup, "journal": NewJournalHandler(db, newTestLogger(), noopEmitter{}).List} {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/?limit=100", nil), user, rig.workspace, role)
			req.SetPathValue("crewId", rig.crew)
			rr := httptest.NewRecorder()
			serve(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", user, where, rr.Code, rr.Body)
			}
			for id := range work {
				want := id != "private" || role == "OWNER" || role == "ADMIN" || role == "MANAGER"
				marks := []string{"zebra-" + id}
				if where == "journal" {
					marks = append(marks, "zebra-"+id+"-end", "zebra-"+id+"-error")
				}
				for _, mark := range marks {
					if got := strings.Contains(rr.Body.String(), mark); got != want {
						t.Errorf("%s on %s sees %s: %v, want %v", user, where, mark, got, want)
					}
				}
			}
		}
	}
}

// Each routine keeps its latest runs, so a called run can outlive the time its
// caller is kept for. The caller decides who reads it and stays as long.
func TestCalledRunKeepsItsAudienceWhenTheCallerExpires(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	db := rig.h.db
	seedVersionedPipeline(t, db, rig.workspace, "called-routine", "called-routine")
	// A replay of a private run calls a routine that records no chat; a
	// scheduled run of a routine written in a chat calls one that records it.
	rig.addRun(t, "ra-replay", "manual", "", rig.run)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	rig.addRun(t, "ra-from-private", "call_pipeline", "ra-replay", "")
	rig.addRun(t, "ra-from-schedule", "call_pipeline", "ra-schedule", "")
	execOrFatal(t, db, `UPDATE pipeline_runs SET chat_origin_id=NULL WHERE id='ra-from-private'`)
	execOrFatal(t, db, `UPDATE pipeline_runs SET status='completed', started_at='2020-01-01T00:00:00.000000000Z'`)
	execOrFatal(t, db, `UPDATE pipeline_runs SET pipeline_id=(SELECT id FROM pipelines WHERE slug='called-routine' AND workspace_id=pipeline_runs.workspace_id) WHERE id IN ('ra-from-private','ra-from-schedule')`)
	for _, id := range []string{"ra-new-1", "ra-new-2"} { // the runs the calling routine keeps
		rig.addRun(t, id, "schedule", "some-schedule", "")
		execOrFatal(t, db, `UPDATE pipeline_runs SET started_at='2099-01-01T00:00:00.000000000Z' WHERE id=?`, id)
	}
	check := func(when string) {
		t.Helper()
		for id, want := range map[string]int{"ra-from-private": http.StatusForbidden, "ra-from-schedule": http.StatusOK} {
			for user, want := range map[string]int{"ra-member": want, "ra-manager": http.StatusOK} {
				if got := rig.call(user, http.MethodGet, "/pipeline-runs/"+id, ""); got.Code != want {
					t.Errorf("%s: %s opens %s: %d, want %d", when, user, id, got.Code, want)
				}
			}
		}
	}
	check("before retention")
	for range 3 {
		if _, err := pipeline.SweepRunRetention(t.Context(), db, nil, rig.workspace, 90, 2); err != nil {
			t.Fatal(err)
		}
	}
	check("after retention")
	// Nothing is kept for good: once the called runs go, so do the runs above.
	for range 4 {
		if _, err := pipeline.SweepRunRetention(t.Context(), db, nil, rig.workspace, 90, 0); err != nil {
			t.Fatal(err)
		}
	}
	var left int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE started_at<'2021'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d expired runs left, %v", left, err)
	}
}
