package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

type recordedEvents struct {
	mu     sync.Mutex
	events []string
}

func (r *recordedEvents) BroadcastWorkspace(_, eventType string, payload any) {
	b, _ := json.Marshal(payload)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, eventType+" "+string(b))
}

func (r *recordedEvents) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.events, "\n")
}

// runListRig journals for real: a routine that calls another one, started by
// an agent from a chat, and the same routine started by hand.
type runListRig struct {
	*runAudienceRig
	events *recordedEvents
	caller string // the run started from the chat
	replay string // its replay, which also calls the inner routine
	manual string // the run started by hand
}

func newRunListRig(t *testing.T) *runListRig {
	t.Helper()
	rig := &runListRig{runAudienceRig: newRunAudienceRig(t), events: &recordedEvents{}}
	db := rig.h.db
	const inner = `{"dsl_version":"1.0","name":"inner","steps":[{"id":"innerstep","type":"transform","transform":{"input":"MARK-NESTED","expression":"."}}]}`
	const outer = `{"dsl_version":"1.0","name":"outer","steps":[{"id":"own","type":"transform","transform":{"input":"MARK-STEP-OUT","expression":"."}},{"id":"call","type":"call_pipeline","pipeline_slug":"inner"}]}`
	seedVersionedPipeline(t, db, rig.workspace, "inner", "inner")
	seedVersionedPipeline(t, db, rig.workspace, "outer", "outer")
	for id, def := range map[string]string{"inner": inner, "outer": outer} {
		execOrFatal(t, db, `UPDATE pipelines SET definition_json=? WHERE id=?`, def, id)
		execOrFatal(t, db, `UPDATE pipeline_versions SET definition_json=? WHERE pipeline_id=?`, def, id)
	}
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{})
	h := NewPipelineHandler(db, newTestLogger(), &stubRunner{output: "unused"}, writer)
	h.runTokenSecret = "private-origin-test-secret"
	h.SetRunStore(pipeline.NewRunStore(db))
	h.SetWSBroadcaster(rig.events)
	run := func(handler http.HandlerFunc, req *http.Request, status string) string {
		rr := httptest.NewRecorder()
		handler(rr, req)
		var result struct {
			RunID  string `json:"run_id"`
			Status string `json:"status"`
		}
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &result) != nil || result.RunID == "" || (status != "" && result.Status != status) {
			t.Fatalf("run routine: %d %s", rr.Code, rr.Body.String())
		}
		return result.RunID
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/pipelines/run", jsonBody(map[string]any{
		"workspace_id": rig.workspace, "slug": "outer", "invoking_crew_id": rig.crew, "invoking_agent_id": rig.agent,
		"source_run_id": rig.chatIssueFixture.run, "inputs": map[string]any{"note": "MARK-INPUT"},
	}))
	req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(
		internaltoken.DeriveAgentRunKey(h.runTokenSecret, rig.workspace, rig.crew), rig.workspace, rig.agent, rig.chatIssueFixture.run))
	// Whether an agent's own run gets through the call step is not the point here.
	rig.caller = run(h.InternalRun, req, "")
	replay := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
	replay.SetPathValue("runId", rig.caller)
	rig.replay = run(h.ReplayRun, withWorkspaceUser(replay, "ra-owner", rig.workspace, "OWNER"), "COMPLETED")
	private := rig.events.all()
	for _, mark := range []string{"MARK-INPUT", "MARK-STEP-OUT", "MARK-NESTED"} {
		if strings.Contains(private, mark) {
			t.Errorf("workspace channel carries %s of a private run", mark)
		}
	}
	if !strings.Contains(private, "pipeline.run.completed") || !strings.Contains(private, rig.caller) {
		t.Errorf("workspace channel lost the progress of the private run: %s", private)
	}

	manual := httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"inputs": map[string]any{"note": "OPEN-INPUT"}}))
	manual.SetPathValue("slug", "outer")
	rig.manual = run(h.Run, withWorkspaceUser(manual, "ra-owner", rig.workspace, "OWNER"), "COMPLETED")
	// Every member gets the channel at once, so nobody's inputs are on it.
	if all := rig.events.all(); strings.Contains(all, "OPEN-INPUT") || !strings.Contains(all, rig.manual) {
		t.Errorf("workspace channel of a manual run: %s", all)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return rig
}

// oldEntry stores a journal entry as it was written before entries named the
// chat they came from.
func (rig *runListRig) oldEntry(t *testing.T, id, kind, run, text string) {
	t.Helper()
	execOrFatal(t, rig.h.db, `INSERT INTO journal_entries(id,workspace_id,actor_id,entry_type,actor_type,summary,payload,ts)
		VALUES(?,?,?,?,'orchestrator','old entry',json_object('pipeline_id','outer','run_id',?,'error_message',?),'2026-12-20T08:00:00.000000000Z')`,
		id, rig.workspace, run, kind, run, text)
}

func TestRunListsAndJournalFollowTheRunAudience(t *testing.T) {
	rig := newRunListRig(t)
	rig.share(t)
	db := rig.h.db
	execOrFatal(t, db, `UPDATE pipeline_runs SET status='failed', error_message='MARK-ERROR', error_fingerprint='private-print' WHERE id=?`, rig.caller)
	execOrFatal(t, db, `UPDATE pipeline_runs SET status='failed', error_message='OPEN-ERROR', error_fingerprint='open-print' WHERE id=?`, rig.manual)
	rig.addRun(t, "ra-old", "call_pipeline", "", "")
	rig.addRun(t, "ra-old-replay", "manual", "ra-old", "ra-old")
	rig.addRun(t, "ra-old-schedule", "schedule", "some-schedule", "")
	rig.oldEntry(t, "je-old", "pipeline.step.failed", "ra-old", "MARK-OLD")
	rig.oldEntry(t, "je-old-replay", "pipeline.step.failed", "ra-old-replay", "MARK-REPLAY")
	rig.oldEntry(t, "je-old-schedule", "pipeline.step.failed", "ra-old-schedule", "OPEN-SCHEDULE")

	ws := "/api/v1/workspaces/" + rig.workspace
	for _, tc := range []struct {
		path          string
		private, open []string
	}{
		{"/api/v1/journal?limit=200&workspace_id=" + rig.workspace,
			[]string{"MARK-INPUT", "MARK-OLD", "MARK-REPLAY"}, []string{"OPEN-INPUT", "OPEN-SCHEDULE"}},
		{ws + "/pipelines/outer/runs", []string{"MARK-INPUT"}, []string{"OPEN-INPUT"}},
		{ws + "/pipelines/outer/runs?include_steps=1&limit=200", []string{"MARK-INPUT", "MARK-OLD"}, []string{"OPEN-INPUT", "OPEN-SCHEDULE"}},
		{ws + "/pipelines/outer/run-records", []string{"MARK-ERROR", rig.caller}, []string{"OPEN-ERROR", rig.manual}},
		{ws + "/pipeline-runs?limit=200", []string{"MARK-ERROR", rig.caller}, []string{"OPEN-ERROR", rig.manual}},
		{ws + "/pipelines/runs/errors", []string{"MARK-ERROR"}, []string{"OPEN-ERROR"}},
		// The list of all runs says that a run was there, without its text.
		{"/api/v1/runs?limit=100&workspace_id=" + rig.workspace, nil, []string{rig.caller, rig.manual}},
		{"/api/v1/runs/" + rig.caller + "?workspace_id=" + rig.workspace, nil, []string{rig.caller}},
	} {
		get := func(user string) (int, string) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+rig.tokens[user])
			rr := httptest.NewRecorder()
			rig.router.ServeHTTP(rr, req)
			return rr.Code, rr.Body.String()
		}
		for _, user := range runAudienceReaders {
			code, body := get(user)
			for _, mark := range append(append([]string{}, tc.private...), tc.open...) {
				if code != http.StatusOK || !strings.Contains(body, mark) {
					t.Errorf("%s lost %s on %s: %d", user, mark, tc.path, code)
				}
			}
		}
		for _, user := range runAudienceOutsiders {
			code, body := get(user)
			for _, mark := range append([]string{"MARK-ERROR", "MARK-INPUT", "MARK-OLD"}, tc.private...) {
				if strings.Contains(body, mark) {
					t.Errorf("%s sees %s on %s", user, mark, tc.path)
				}
			}
			for _, mark := range tc.open {
				if !strings.Contains(body, mark) {
					t.Errorf("%s lost %s on %s: %d", user, mark, tc.path, code)
				}
			}
		}
	}

	rig.checkStepOutputs(t, "with its run")

	// Retention deletes the runs' rows; a called routine never has one.
	execOrFatal(t, db, `DELETE FROM pipeline_runs WHERE id IN (?,?)`, rig.replay, rig.caller)
	rig.checkStepOutputs(t, "after the run was pruned")
	for user, want := range map[string]bool{"author": true, "ra-admin": true, "ra-manager": true, "ra-viewer": false} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/journal?limit=200&workspace_id="+rig.workspace, nil)
		req.Header.Set("Authorization", "Bearer "+rig.tokens[user])
		rr := httptest.NewRecorder()
		rig.router.ServeHTTP(rr, req)
		if strings.Contains(rr.Body.String(), "MARK-INPUT") != want {
			t.Errorf("after the run was pruned %s sees its inputs = %v, want %v", user, !want, want)
		}
	}
}

// checkStepOutputs reads the outputs of both routines. All runs wrote the
// same ones: everyone sees the run started by hand, readers of the chat more.
// A called routine has no run of its own that would say who started it, so its
// steps are for those who look after the workspace and readers of the chat.
func (rig *runListRig) checkStepOutputs(t *testing.T, when string) {
	t.Helper()
	for user, reader := range map[string]bool{"author": true, "ra-participant": true, "ra-owner": true, "ra-manager": true, "ra-viewer": false} {
		for slug, mark := range map[string]string{"outer": "MARK-STEP-OUT", "inner": "MARK-NESTED"} {
			rr := rig.call(user, http.MethodGet, "/pipelines/"+slug+"/runs?include_steps=1&limit=200", "")
			steps := 0
			var entries []struct {
				EntryType string          `json:"entry_type"`
				Payload   json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &entries); err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.EntryType == "pipeline.step.completed" && strings.Contains(string(e.Payload), mark) {
					steps++
				}
			}
			if (steps < 1 && (reader || slug == "outer")) || (steps > 1) != reader {
				t.Errorf("%s: %s sees %d outputs of %s", when, user, steps, slug)
			}
		}
	}
}

// The live journal and an agent's recall have no reader to check, so they get
// only what the whole workspace may read.
func TestRoutineEntriesOfAPrivateChatAreNotWorkspaceWide(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	for name, tc := range map[string]struct {
		payload map[string]any
		open    bool
	}{
		"run from the chat":       {map[string]any{"run_id": rig.run}, false},
		"called run without row":  {map[string]any{"run_id": "nested", chataudience.RoutineChatKey: rig.chat}, false},
		"schedule of the routine": {map[string]any{"run_id": "ra-schedule"}, true},
		"no run":                  {map[string]any{}, false},
	} {
		for _, kind := range []string{"pipeline.run.started", "pipeline.step.completed", "run.agent_span"} {
			payload := map[string]any{"inputs_preview": "WHAT-WAS-ASKED", "output_preview": "WHAT-WAS-SAID"}
			for field, value := range tc.payload {
				payload[field] = value
			}
			got, err := chataudience.JournalText{WorkspaceID: rig.workspace, EntryType: kind, Payload: payload}.IsWorkspaceWide(t.Context(), rig.h.db)
			if err != nil || got != tc.open {
				t.Errorf("%s, %s: workspace-wide = %v (%v), want %v", name, kind, got, err, tc.open)
			}
			raw, _ := json.Marshal(journal.WithholdText(journal.Entry{Type: journal.EntryType(kind), Payload: payload}))
			if strings.Contains(string(raw), "WHAT-WAS") || strings.Contains(string(raw), rig.chat) {
				t.Errorf("%s, %s: a member gets %s", name, kind, raw)
			}
		}
	}
}

// A step of a routine works in a chat no person opened. Why its command failed
// still belongs to the chat the routine was started from.
func TestStepErrorFollowsTheChatOfTheRoutine(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	// Each run has its own chat for its steps. One of before runs were kept with
	// it says nothing, so what was said there stays with the roles.
	stepChat := map[string]string{rig.run: "step-private", "ra-schedule": "step-open", "": "step-old"}
	for run, chat := range stepChat {
		execOrFatal(t, rig.h.db, `INSERT INTO chats(id,workspace_id,agent_id,origin,pipeline_run_id,pipeline_step_id) VALUES(?,?,?,'ROUTINE',NULLIF(?,''),'step')`, chat, rig.workspace, rig.agent, run)
	}
	for id, run := range map[string]string{"je-private": rig.run, "je-open": "ra-schedule", "je-old": ""} {
		execOrFatal(t, rig.h.db, `INSERT INTO journal_entries(id,workspace_id,trace_id,entry_type,actor_type,summary,payload,refs,ts)
			VALUES(?,?,?,'exec.command','agent','command failed',json_object('error_message','WHY-'||?),json_object('chat_id',?),'2026-12-20T08:00:00.000000000Z')`,
			id, rig.workspace, run, id, stepChat[run])
	}
	for _, user := range append(append([]string{}, runAudienceReaders...), runAudienceOutsiders...) {
		reader := user == "author" || user == "ra-participant" || user == "ra-owner" || user == "ra-admin" || user == "ra-manager"
		for _, path := range []string{"/api/v1/journal?limit=200&workspace_id=" + rig.workspace, "/api/v1/journal/je-private?workspace_id=" + rig.workspace} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+rig.tokens[user])
			rr := httptest.NewRecorder()
			rig.router.ServeHTTP(rr, req)
			body := rr.Body.String()
			if !strings.Contains(body, "je-private") || strings.Contains(body, "WHY-je-private") != reader {
				t.Errorf("%s on %s: %d, reads the private error = %v, want %v", user, path, rr.Code, !reader, reader)
			}
			if strings.Contains(path, "limit") && !strings.Contains(body, "WHY-je-open") {
				t.Errorf("%s lost the error of a scheduled run", user)
			}
			role := user == "ra-owner" || user == "ra-admin" || user == "ra-manager"
			if strings.Contains(path, "limit") && strings.Contains(body, "WHY-je-old") != role {
				t.Errorf("%s reads the error of a chat without a run = %v, want %v", user, !role, role)
			}
		}
	}
	for run, open := range map[string]bool{rig.run: false, "ra-schedule": true, "": false} {
		got, err := chataudience.JournalText{WorkspaceID: rig.workspace, EntryType: "exec.command", TraceID: run,
			Refs: map[string]any{"chat_id": stepChat[run]}, Payload: map[string]any{"error_message": "why"}}.IsWorkspaceWide(t.Context(), rig.h.db)
		if err != nil || got != open {
			t.Errorf("live error of %s: workspace-wide = %v (%v), want %v", run, got, err, open)
		}
	}
}
