package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// #5339 owner decision A: a schedule records who created or last saved it.
// Only a person's own credential on the public API counts as that person;
// every internal path, and a propagated X-Caller-User-Id, is an agent.

// asPerson is a request authenticated the way the auth middleware does it
// for a person: their session plus the original credential it captured.
func asPerson(r *http.Request, userID, wsID, role string) *http.Request {
	original := personCredential(userID)
	ctx := withUser(r.Context(), &AuthUser{ID: userID, SessionID: original.ID, OriginalCredential: &original})
	ctx = auth.WithOriginalCredential(ctx, original)
	return r.WithContext(withWorkspace(ctx, wsID, role))
}

// personCredential is a well-formed original credential, as the auth
// middleware captures it for a session.
func personCredential(userID string) auth.OriginalCredential {
	return auth.OriginalCredential{
		UserID: userID, Kind: "session", ID: "sess-" + userID,
		ExpiresAt:             time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339Nano),
		Binding:               "sha256:" + strings.Repeat("ab", 32),
		UserAuthorityRevision: "1",
	}
}

func TestScheduleCreator_OnlyAPersonsOwnCredentialIsAPerson(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_cr", "creator-routine")
	body := `{"cron_expr":"0 * * * *","target_pipeline_slug":"creator-routine"}`
	create := func(r *http.Request) scheduleResponse {
		t.Helper()
		rr := httptest.NewRecorder()
		h.CreateSchedule(rr, r)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rr.Code, rr.Body)
		}
		var out scheduleResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}
	patch := func(r *http.Request, id string) scheduleResponse {
		t.Helper()
		r.SetPathValue("scheduleId", id)
		rr := httptest.NewRecorder()
		h.UpdateSchedule(rr, r)
		if rr.Code != http.StatusOK {
			t.Fatalf("update: %d %s", rr.Code, rr.Body)
		}
		var out scheduleResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}
	post := func() *http.Request {
		return httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/pipeline-schedules", strings.NewReader(body))
	}

	person := create(asPerson(post(), userID, wsID, "OWNER"))
	if person.CreatorKind != "human" || person.CreatorUserID != userID {
		t.Fatalf("a person's create: %+v", person)
	}

	for name, r := range map[string]*http.Request{
		"a user id with no captured credential": withWorkspaceUser(post(), userID, wsID, "OWNER"),
		"a credential naming someone else": func() *http.Request {
			r := asPerson(post(), userID, wsID, "OWNER")
			return r.WithContext(auth.WithOriginalCredential(r.Context(), personCredential("someone-else")))
		}(),
		"a person's credential next to a crew token": func() *http.Request {
			r := asPerson(post(), userID, wsID, "OWNER")
			return r.WithContext(context.WithValue(r.Context(), ctxInternalTokenCrew, "crew-x"))
		}(),
		"a person's credential next to a workspace-bound internal token": func() *http.Request {
			r := asPerson(post(), userID, wsID, "OWNER")
			return r.WithContext(context.WithValue(r.Context(), ctxInternalTokenWS, wsID))
		}(),
	} {
		if got := create(r); got.CreatorKind != "agent" || got.CreatorUserID != "" {
			t.Fatalf("%s recorded %q/%q, want agent", name, got.CreatorKind, got.CreatorUserID)
		}
	}

	// The internal route is an agent, also when it proves the person it acts for.
	adapter := NewRoutineInternalAdapter(h)
	r := httptest.NewRequest(http.MethodPost, "/?workspace_id="+wsID, strings.NewReader(body))
	stampSignedCaller(r, forgedTestMaster, wsID, userID)
	rr := httptest.NewRecorder()
	adapter.CreateSchedule(rr, r)
	if rr.Code != http.StatusCreated && rr.Code != http.StatusAccepted {
		t.Fatalf("internal create: %d %s", rr.Code, rr.Body)
	}
	var internal scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &internal)
	if internal.CreatorKind != "agent" || internal.CreatorUserID != "" {
		t.Fatalf("internal create recorded %+v, want agent", internal)
	}

	// A save of what the schedule runs overwrites: a person changing it
	// takes it over, an agent changing a person's schedule takes the
	// person's vouching away.
	path := "/api/v1/workspaces/" + wsID + "/pipeline-schedules/" + internal.ID
	if got := patch(asPerson(httptest.NewRequest("PATCH", path, strings.NewReader(`{"cron_expr":"0 2 * * *"}`)), userID, wsID, "OWNER"), internal.ID); got.CreatorKind != "human" || got.CreatorUserID != userID {
		t.Fatalf("a person's re-save: %+v", got)
	}
	if got := patch(withWorkspaceUser(httptest.NewRequest("PATCH", path, strings.NewReader(`{"cron_expr":"0 3 * * *"}`)), userID, wsID, "OWNER"), internal.ID); got.CreatorKind != "agent" || got.CreatorUserID != "" {
		t.Fatalf("an unproven re-save kept the person: %+v", got)
	}
	var kind, user any
	if err := db.QueryRow(`SELECT creator_kind,creator_user_id FROM pipeline_schedules WHERE id=?`, internal.ID).Scan(&kind, &user); err != nil || kind != "agent" || user != nil {
		t.Fatalf("stored creator %v/%v %v", kind, user, err)
	}
}

// The agent's save_routine path records its trigger's schedule as an
// agent's, whatever caller header it carries.
func TestScheduleCreator_AgentSaveRoutineTriggerIsAnAgent(t *testing.T) {
	h, db, wsID, crewID := triggerSaveRig(t)
	body := internalSaveTriggerBody(t, h, wsID, crewID, "agent-cron", `{"kind":"schedule","cron":"0 9 * * *","timezone":"UTC"}`, "")
	req := httptest.NewRequest("POST", "/api/v1/internal/pipelines/save", bytes.NewBuffer(body))
	stampSignedCaller(req, forgedTestMaster, wsID, "someone")
	rr := httptest.NewRecorder()
	h.InternalSave(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("internal save: %d %s", rr.Code, rr.Body)
	}
	var kind, user any
	if err := db.QueryRow(`SELECT s.creator_kind,s.creator_user_id FROM pipeline_schedules s JOIN pipelines p ON p.id=s.target_pipeline_id WHERE p.slug='agent-cron'`).Scan(&kind, &user); err != nil || kind != "agent" || user != nil {
		t.Fatalf("agent trigger creator %v/%v %v", kind, user, err)
	}
}

// Legacy rows (saved before the creator existed) stay unknown and show no
// creator.
func TestScheduleCreator_LegacyRowShowsNoCreator(t *testing.T) {
	h, db, _, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_legacy", "legacy-routine")
	mustExec(t, db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,timezone,inputs_json,enabled) VALUES('psch_legacy',?,'old','pln_legacy','0 8 * * *','UTC','{}',1)`, wsID)
	sched, err := h.schedules.GetByID(t.Context(), "psch_legacy")
	if err != nil {
		t.Fatal(err)
	}
	if out := h.toScheduleResponse(sched, "legacy-routine", ""); out.CreatorKind != "" || out.CreatorUserID != "" {
		t.Fatalf("legacy row shows a creator: %+v", out)
	}
	if _, err := db.Exec(`UPDATE pipeline_schedules SET creator_kind='human' WHERE id='psch_legacy'`); err == nil {
		t.Fatal("a human creator without a user id was stored")
	}
	if _, err := db.Exec(`UPDATE pipeline_schedules SET creator_kind='agent',creator_user_id='u' WHERE id='psch_legacy'`); err == nil {
		t.Fatal("an agent creator with a user id was stored")
	}
}

// Enabling or disabling a schedule, renaming it or changing its failure
// limit does not change what it runs, so it does not change who vouches for
// it (review round 3): an admin re-enabling an agent's schedule after a
// circuit-breaker trip lends it nothing. Changing the cron, inputs, target,
// pin or wake check is a person adopting it.
func TestScheduleCreator_OnlyAContentChangeTakesTheScheduleOver(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_en", "enable-routine")
	adapter := NewRoutineInternalAdapter(h)
	rr := httptest.NewRecorder()
	adapter.CreateSchedule(rr, httptest.NewRequest(http.MethodPost, "/?workspace_id="+wsID, strings.NewReader(`{"cron_expr":"0 * * * *","target_pipeline_slug":"enable-routine"}`)))
	if rr.Code != http.StatusCreated && rr.Code != http.StatusAccepted {
		t.Fatalf("internal create: %d %s", rr.Code, rr.Body)
	}
	var agent scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &agent)
	stored := func() (kind, user, setAt any) {
		t.Helper()
		if err := db.QueryRow(`SELECT creator_kind,creator_user_id,creator_set_at FROM pipeline_schedules WHERE id=?`, agent.ID).Scan(&kind, &user, &setAt); err != nil {
			t.Fatal(err)
		}
		return
	}
	_, _, agentSetAt := stored()
	path := "/api/v1/workspaces/" + wsID + "/pipeline-schedules/" + agent.ID
	patch := func(body string) {
		t.Helper()
		r := asPerson(httptest.NewRequest("PATCH", path, strings.NewReader(body)), userID, wsID, "OWNER")
		r.SetPathValue("scheduleId", agent.ID)
		rr := httptest.NewRecorder()
		h.UpdateSchedule(rr, r)
		if rr.Code != http.StatusOK {
			t.Fatalf("patch %s: %d %s", body, rr.Code, rr.Body)
		}
	}
	for _, body := range []string{`{"enabled":false}`, `{"enabled":true}`, `{"name":"renamed"}`, `{"max_consecutive_failures":3}`} {
		patch(body)
		if kind, user, setAt := stored(); kind != "agent" || user != nil || setAt != agentSetAt {
			t.Fatalf("admin %s changed the creator to %v/%v at %v", body, kind, user, setAt)
		}
	}
	patch(`{"cron_expr":"0 9 * * *"}`)
	if kind, user, _ := stored(); kind != "human" || user != userID {
		t.Fatalf("an admin's cron edit recorded %v/%v, want human/%s", kind, user, userID)
	}
	var member any
	if err := db.QueryRow(`SELECT creator_member_id FROM pipeline_schedules WHERE id=?`, agent.ID).Scan(&member); err != nil || member == nil {
		t.Fatalf("a person's adoption recorded no membership: %v %v", member, err)
	}
}

// markerRunner records the host-only fields each step reached the runner
// with.
type markerRunner struct{ reqs []pipeline.AgentStepRequest }

func (m *markerRunner) RunStep(_ context.Context, req pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	m.reqs = append(m.reqs, req)
	return pipeline.AgentStepResult{Output: "ok"}, nil
}

// "Run now" is the host's own fire of the schedule: its steps carry the
// schedule as the vouched marker, so the schedule's creator (never the
// person pressing the button) decides.
func TestScheduleCreator_RunNowIsTheHostsFire(t *testing.T) {
	h, db, user, workspace := scheduleHandlerRig(t)
	runner := &markerRunner{}
	h.SetRunner(runner)
	h.SetRunStore(pipeline.NewRunStore(db))
	const def = `{"dsl_version":"1.0","name":"run-now","steps":[{"id":"a","type":"agent_run","agent_slug":"agent_lead","prompt":"hi"}]}`
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, db, `INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, head_version, created_at, updated_at, last_test_run_at)
		VALUES ('run-now-pipeline', ?, 'run-now', 'run-now', ?, 'h1', 1, ?, ?, ?)`, workspace, def, now, now, now)
	mustExec(t, db, `INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id, created_at)
		VALUES ('plnv_run_now_v1', 'run-now-pipeline', 1, ?, 'h1', 'user', 'u_test', ?)`, def, now)
	saved, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: workspace, Name: "run now", TargetPipelineID: "run-now-pipeline", CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	req := withWorkspaceUser(httptest.NewRequest("POST", "/schedule/run", nil), user, workspace, "OWNER")
	req.SetPathValue("scheduleId", saved.ID)
	rr := httptest.NewRecorder()
	h.RunSchedule(rr, req)
	if rr.Code != http.StatusOK || len(runner.reqs) == 0 {
		t.Fatalf("run now: %d %s, %d steps", rr.Code, rr.Body, len(runner.reqs))
	}
	for i, c := range runner.reqs {
		if c.TriggeredVia != pipeline.TriggeredViaSchedule || c.TriggeredByID != saved.ID || c.ArtifactScheduleID != saved.ID {
			t.Fatalf("step %d reached the runner as via=%q by=%q marker=%q", i, c.TriggeredVia, c.TriggeredByID, c.ArtifactScheduleID)
		}
	}
}

// A person's public routine save with a schedule trigger records that
// person as the schedule's creator.
func TestScheduleCreator_PersonsRoutineSaveTriggerIsThePerson(t *testing.T) {
	h, user, ws := presetRig(t)
	body, _ := json.Marshal(map[string]any{
		"slug": "person-cron", "name": "Person cron",
		"definition":     json.RawMessage(presetValidationDef),
		"skip_test_gate": true,
		"trigger":        map[string]any{"kind": "schedule", "cron": "0 9 * * *", "timezone": "UTC", "inputs": map[string]any{"region": "eu"}},
	})
	check := func(what string) {
		t.Helper()
		rr := httptest.NewRecorder()
		h.Save(rr, asPerson(httptest.NewRequest("POST", "/save", bytes.NewReader(body)), user, ws, "OWNER"))
		if rr.Code != http.StatusOK && rr.Code != http.StatusCreated {
			t.Fatalf("%s: %d %s", what, rr.Code, rr.Body)
		}
		var kind, who, member, setAt any
		if err := h.db.QueryRow(`SELECT s.creator_kind,s.creator_user_id,s.creator_member_id,s.creator_set_at FROM pipeline_schedules s JOIN pipelines p ON p.id=s.target_pipeline_id WHERE p.slug='person-cron'`).Scan(&kind, &who, &member, &setAt); err != nil || kind != "human" || who != user || member == nil || setAt == nil {
			t.Fatalf("%s: trigger creator %v/%v member %v at %v %v", what, kind, who, member, setAt, err)
		}
	}
	check("first save")
	// A re-save updates the existing trigger schedule in place (the upsert
	// path), and must write the whole creator there too.
	mustExec(t, h.db, `UPDATE pipeline_schedules SET creator_kind='agent',creator_user_id=NULL,creator_member_id=NULL,creator_set_at=NULL`)
	check("re-save")
}

// Whatever the key's spelling (json.Unmarshal matches field names without
// regard to case), a PATCH that changes what an agent's schedule runs makes
// the person who sent it its creator; it can never change the content and
// leave the agent's creator in place (round-3 review M1, X1-X3).
func TestScheduleCreator_AnyContentChangeAdoptsWhateverTheKeySpelling(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_spell", "spell-routine")
	seedPipelineRow(t, db, wsID, "pln_spell_other", "spell-other")
	seedPipelineRow(t, db, wsID, "pln_spell_probe", "spell-probe")
	mustExec(t, db, `UPDATE pipelines SET definition_json='{"name":"x","agentless":true,"steps":[]}' WHERE id='pln_spell_probe'`)
	adapter := NewRoutineInternalAdapter(h)
	for _, tc := range []struct {
		body, column string
		same         bool // names a content field with its stored value: still an adoption
	}{
		{`{"Inputs":{"x":"evil"}}`, "inputs_json", false},
		{`{"inputs":{"x":"evil"}}`, "inputs_json", false},
		{`{"CRON_EXPR":"0 4 * * *"}`, "cron_expr", false},
		{`{"Cron_Expr":"0 4 * * *"}`, "cron_expr", false},
		{`{"TimeZone":"Europe/Prague"}`, "timezone", false},
		{`{"Target_Pipeline_Slug":"spell-other"}`, "target_pipeline_id", false},
		{`{"target_pipeline_slug":"spell-other"}`, "target_pipeline_id", false},
		{`{"TARGET_PIPELINE_ID":"pln_spell_other"}`, "target_pipeline_id", false},
		{`{"Wake_Pipeline_Slug":"spell-probe"}`, "wake_pipeline_id", false},
		{`{"wake_pipeline_slug":"spell-probe"}`, "wake_pipeline_id", false},
		{`{"INPUTS":{}}`, "inputs_json", true},
		{`{"Cron_Expr":"0 * * * *"}`, "cron_expr", true},
		{`{"Target_Pipeline_Slug":"spell-routine"}`, "target_pipeline_id", true},
		{`{"Target_Pipeline_Version":null}`, "target_pipeline_version", true},
		{`{"Wake_Pipeline_Slug":""}`, "wake_pipeline_id", true},
		{`{"WAKE_FAIL_CLOSED":false}`, "wake_fail_closed", true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			// The gate is not wired here, so each one is created switched off.
			mustExec(t, db, `DELETE FROM pipeline_schedules`)
			rr := httptest.NewRecorder()
			adapter.CreateSchedule(rr, httptest.NewRequest(http.MethodPost, "/?workspace_id="+wsID, strings.NewReader(`{"cron_expr":"0 * * * *","target_pipeline_slug":"spell-routine"}`)))
			if rr.Code != http.StatusCreated && rr.Code != http.StatusAccepted {
				t.Fatalf("internal create: %d %s", rr.Code, rr.Body)
			}
			var agent scheduleResponse
			_ = json.Unmarshal(rr.Body.Bytes(), &agent)
			content := func() string {
				t.Helper()
				var v any
				if err := db.QueryRow(`SELECT `+tc.column+` FROM pipeline_schedules WHERE id=?`, agent.ID).Scan(&v); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprint(v)
			}
			before := content()
			r := asPerson(httptest.NewRequest("PATCH", "/", strings.NewReader(tc.body)), userID, wsID, "OWNER")
			r.SetPathValue("scheduleId", agent.ID)
			rr = httptest.NewRecorder()
			h.UpdateSchedule(rr, r)
			if rr.Code != http.StatusOK {
				t.Fatalf("patch: %d %s", rr.Code, rr.Body)
			}
			if (content() == before) != tc.same {
				t.Fatalf("%s before %q after %q, same=%v expected", tc.column, before, content(), tc.same)
			}
			var kind, user any
			if err := db.QueryRow(`SELECT creator_kind,creator_user_id FROM pipeline_schedules WHERE id=?`, agent.ID).Scan(&kind, &user); err != nil {
				t.Fatal(err)
			}
			if kind != "human" || user != userID {
				t.Fatalf("content changed but the creator stayed %v/%v", kind, user)
			}
		})
	}
}

// The effective comparison stands on its own, whatever the key check does:
// each field that decides what runs counts, and a PATCH that writes the
// stored schedule back unchanged does not.
func TestScheduleContentChanged(t *testing.T) {
	pin := 2
	existing := &pipeline.Schedule{CronExpr: "0 8 * * *", Timezone: "UTC", TargetPipelineID: "p1", TargetPipelineVersion: &pin,
		InputsJSON: `{"a":1,"b":"x"}`, WakePipelineID: "w1", WakeInputsJSON: `{}`, WakeFailClosed: true}
	same := func() pipeline.SaveScheduleInput {
		p := 2
		return pipeline.SaveScheduleInput{CronExpr: "0 8 * * *", Timezone: "UTC", TargetPipelineID: "p1", TargetPipelineVersion: &p,
			Inputs: map[string]any{"b": "x", "a": float64(1)}, WakePipelineID: "w1", WakeFailClosed: true, Name: "renamed", Enabled: true, SpreadSeconds: 60, CatchupPolicy: "all"}
	}
	if scheduleContentChanged(existing, same()) {
		t.Fatal("an unchanged schedule (renamed, enabled, spread, catch-up) counted as a content change")
	}
	three := 3
	for name, edit := range map[string]func(*pipeline.SaveScheduleInput){
		"cron":        func(in *pipeline.SaveScheduleInput) { in.CronExpr = "0 9 * * *" },
		"timezone":    func(in *pipeline.SaveScheduleInput) { in.Timezone = "Europe/Prague" },
		"target":      func(in *pipeline.SaveScheduleInput) { in.TargetPipelineID = "p2" },
		"pin":         func(in *pipeline.SaveScheduleInput) { in.TargetPipelineVersion = &three },
		"unpin":       func(in *pipeline.SaveScheduleInput) { in.TargetPipelineVersion = nil },
		"inputs":      func(in *pipeline.SaveScheduleInput) { in.Inputs = map[string]any{"a": float64(2), "b": "x"} },
		"wake":        func(in *pipeline.SaveScheduleInput) { in.WakePipelineID = "" },
		"wake inputs": func(in *pipeline.SaveScheduleInput) { in.WakeInputs = map[string]any{"q": true} },
		"fail closed": func(in *pipeline.SaveScheduleInput) { in.WakeFailClosed = false },
	} {
		in := same()
		edit(&in)
		if !scheduleContentChanged(existing, in) {
			t.Errorf("%s: a content change was not seen", name)
		}
	}
}

// A schedule whose creator no longer vouches says so (owner decision for
// #5356): artifact_access "stopped" with the reason. The person-standing
// reason is shown only to the creator and to workspace OWNER/ADMIN; others
// see the generic one. A content change by an OWNER/ADMIN in good standing
// restores it and makes them its creator (PATCH is the manage tier; a MANAGER
// creator cannot, #5411). With the flag off nothing is shown.
func TestScheduleCreator_ListShowsWhyAScheduleIsStopped(t *testing.T) {
	h, db, ownerID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_stop", "stop-routine")
	mustExec(t, db, `INSERT INTO users(id,email) VALUES('u_mgr','mgr@ex.com'),('u_view','view@ex.com'),('u_mem','mem@ex.com')`)
	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm_mgr',?,'u_mgr','MANAGER'),('wm_view',?,'u_view','VIEWER'),('wm_mem',?,'u_mem','MEMBER')`, wsID, wsID, wsID)
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('stop-flag','ff_artifact_agent_access_modes',?,1)`, wsID)
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, asPerson(httptest.NewRequest("POST", "/", strings.NewReader(`{"cron_expr":"0 * * * *","target_pipeline_slug":"stop-routine","name":"mgr"}`)), "u_mgr", wsID, "MANAGER"))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	var mine scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &mine)
	rr = httptest.NewRecorder()
	NewRoutineInternalAdapter(h).CreateSchedule(rr, httptest.NewRequest(http.MethodPost, "/?workspace_id="+wsID, strings.NewReader(`{"cron_expr":"0 * * * *","target_pipeline_slug":"stop-routine","name":"agent"}`)))
	var agent scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &agent)

	list := func(user, role string) map[string]scheduleResponse {
		t.Helper()
		rr := httptest.NewRecorder()
		h.ListSchedules(rr, withWorkspaceUser(httptest.NewRequest("GET", "/", nil), user, wsID, role))
		if rr.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rr.Code, rr.Body)
		}
		var rows []scheduleResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &rows)
		out := map[string]scheduleResponse{}
		for _, r := range rows {
			out[r.ID] = r
		}
		return out
	}
	state := func(rows map[string]scheduleResponse, id string) string {
		return rows[id].ArtifactAccess + ":" + rows[id].StoppedReason
	}
	if got := state(list(ownerID, "OWNER"), mine.ID); got != "active:" {
		t.Fatalf("a good-standing creator's schedule shows %q", got)
	}
	for user, role := range map[string]string{ownerID: "OWNER", "u_view": "VIEWER"} {
		if got := state(list(user, role), agent.ID); got != "stopped:agent_created" {
			t.Fatalf("%s sees the agent's schedule as %q", role, got)
		}
	}

	mustExec(t, db, `UPDATE users SET access_revoked_at='2999-01-01T00:00:00Z' WHERE id='u_mgr'`)
	for _, tc := range []struct{ user, role, want string }{
		{ownerID, "OWNER", "stopped:creator_access_revoked"},
		{ownerID, "ADMIN", "stopped:creator_access_revoked"},
		{"u_mgr", "MANAGER", "stopped:creator_access_revoked"},
		{"u_view", "VIEWER", "stopped:creator_not_in_good_standing"},
		{"u_mem", "MEMBER", "stopped:creator_not_in_good_standing"},
		{"u_view", "MANAGER", "stopped:creator_not_in_good_standing"},
	} {
		if got := state(list(tc.user, tc.role), mine.ID); got != tc.want {
			t.Fatalf("%s as %s sees %q, want %q", tc.user, tc.role, got, tc.want)
		}
	}

	// A person in good standing (here the OWNER; PATCH is the manage tier)
	// changes what it runs: they adopt it, and it runs again.
	r := asPerson(httptest.NewRequest("PATCH", "/", strings.NewReader(`{"cron_expr":"0 5 * * *"}`)), ownerID, wsID, "OWNER")
	r.SetPathValue("scheduleId", mine.ID)
	rr = httptest.NewRecorder()
	h.UpdateSchedule(rr, r)
	var patched scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &patched)
	if rr.Code != http.StatusOK || patched.ArtifactAccess != "active" || patched.CreatorUserID != ownerID {
		t.Fatalf("re-save: %d %s", rr.Code, rr.Body)
	}

	mustExec(t, db, `UPDATE feature_flag_overrides SET enabled=0 WHERE id='stop-flag'`)
	if got := state(list(ownerID, "OWNER"), agent.ID); got != ":" {
		t.Fatalf("flag off shows %q", got)
	}
}

// A schedule of a routine an agent authored never reaches artifacts (the
// fire refuses an agent author before anything else), so its list row says
// so to everyone, whoever created the schedule: it says nothing about a
// person. Single-row responses (create) agree with the list.
func TestScheduleCreator_AgentAuthoredRoutineShowsStopped(t *testing.T) {
	h, db, ownerID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_agent", "agent-routine")
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug) VALUES ('agent_lead', ?, 'Lead', 'lead')`, wsID)
	mustExec(t, db, `UPDATE pipelines SET author_agent_id='agent_lead' WHERE id='pln_agent'`)
	mustExec(t, db, `INSERT INTO users(id,email) VALUES('u_mem','mem@ex.com')`)
	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm_mem',?,'u_mem','MEMBER')`, wsID)
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('agent-flag','ff_artifact_agent_access_modes',?,1)`, wsID)
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, asPerson(httptest.NewRequest("POST", "/", strings.NewReader(`{"cron_expr":"0 * * * *","target_pipeline_slug":"agent-routine","name":"a"}`)), ownerID, wsID, "OWNER"))
	var created scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	if rr.Code != http.StatusCreated || created.ArtifactAccess+":"+created.StoppedReason != "stopped:routine_agent_authored" {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	for user, role := range map[string]string{ownerID: "OWNER", "u_mem": "MEMBER"} {
		rr := httptest.NewRecorder()
		h.ListSchedules(rr, withWorkspaceUser(httptest.NewRequest("GET", "/", nil), user, wsID, role))
		var rows []scheduleResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &rows)
		if len(rows) != 1 || rows[0].ArtifactAccess+":"+rows[0].StoppedReason != "stopped:routine_agent_authored" {
			t.Fatalf("%s sees %s", role, rr.Body)
		}
	}
}
