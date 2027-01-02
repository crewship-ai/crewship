package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

type agentScheduleRig struct {
	db                       *sql.DB
	h                        *PipelineHandler
	a                        *RoutineInternalAdapter
	ws, crew, other, user, r string
}

const plainRecipe = `{"dsl_version":"1.0","name":"r","steps":[{"id":"t","type":"transform","transform":{"input":"\"x\"","expression":"."}}]}`

// newAgentScheduleRig has a live routine "plain" of the agent's crew, without a
// schedule, and another crew.
func newAgentScheduleRig(t *testing.T, level string) *agentScheduleRig {
	t.Helper()
	db, ws, crew, user, res := autonomyRig(t, level)
	h := NewPipelineHandler(db, newTestLogger(), pipelineAgentRunnerStub{}, nil)
	h.SetScheduleStore(pipeline.NewScheduleStore(db))
	h.SetSaveTokenSecret([]byte(testSaveTokenSecret1371))
	r := &agentScheduleRig{db: db, h: h, a: NewRoutineInternalAdapter(h), ws: ws, crew: crew, user: user}
	r.a.SetAutonomyGate(res, nil)
	r.other = seedCrewRow(t, db, "cr-other", ws, "Other", "other")
	if rr := doInternalSave(t, h, internalSaveBody(t, ws, "plain", crew, plainRecipe)); rr.Code != http.StatusCreated {
		t.Fatalf("save: %d %s", rr.Code, rr.Body)
	}
	if err := db.QueryRow(`SELECT id FROM pipelines WHERE slug='plain'`).Scan(&r.r); err != nil {
		t.Fatal(err)
	}
	return r
}

// agentSaves saves the routine again, as an agent does, with a trigger.
func (r *agentScheduleRig) agentSaves(t *testing.T, definition, trigger string) map[string]any {
	t.Helper()
	body := strings.TrimSuffix(strings.TrimSpace(internalSaveBody(t, r.ws, "plain", r.crew, definition)), "}") + `,"trigger":` + trigger + `}`
	rr := doInternalSave(t, r.h, body)
	if rr.Code != http.StatusCreated {
		t.Fatalf("agent save: %d %s", rr.Code, rr.Body)
	}
	var out struct {
		Trigger map[string]any `json:"trigger"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Trigger
}

func every(minutes int) string {
	return fmt.Sprintf(`{"kind":"schedule","cron":"*/%d * * * *"}`, minutes)
}

// agentPlans asks for a schedule through the agents' schedule door.
func (r *agentScheduleRig) agentPlans(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	r.a.CreateSchedule(rr, boundInternalReq(http.MethodPost, "/?workspace_id="+r.ws, body, r.ws, r.crew))
	return rr
}

// personEdits is an administrator's PATCH of a schedule.
func (r *agentScheduleRig) personEdits(t *testing.T, id, body string) {
	t.Helper()
	if code, answer := r.personTries(t, id, body); code != http.StatusOK {
		t.Errorf("person's edit: %d %s", code, answer)
	}
}

func (r *agentScheduleRig) personTries(t *testing.T, id, body string) (int, string) {
	t.Helper()
	req := withWorkspaceUser(httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(body)), r.user, r.ws, "OWNER")
	req.SetPathValue("scheduleId", id)
	rr := httptest.NewRecorder()
	r.h.UpdateSchedule(rr, req)
	return rr.Code, rr.Body.String()
}

func (r *agentScheduleRig) personPlans(t *testing.T, enabled bool) string {
	t.Helper()
	s, err := pipeline.NewScheduleStore(r.db).SaveValidated(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: r.ws, Name: "by a person", TargetPipelineID: r.r,
		CronExpr: "0 3 * * 1", Enabled: enabled, CreatorKind: pipeline.ScheduleCreatorHuman, CreatorUserID: r.user})
	if err != nil {
		t.Fatal(err)
	}
	return s.ID
}

// rows is every schedule, whole.
func (r *agentScheduleRig) rows(t *testing.T) string {
	t.Helper()
	var out string
	if err := r.db.QueryRow(`SELECT COALESCE(group_concat(line, char(10)), '') FROM (SELECT json_array(id, name, target_pipeline_id, cron_expr, timezone, inputs_json, enabled,
		activation, next_run_at, wake_pipeline_id, catchup_policy, spread_seconds, max_consecutive_failures, creator_kind, creator_user_id, creator_member_id, creator_set_at,
		creator_setup_sha256, updated_at, deleted_at) AS line FROM pipeline_schedules ORDER BY id)`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustScan(t *testing.T, db *sql.DB, into any, q string, args ...any) {
	t.Helper()
	if err := db.QueryRow(q, args...).Scan(into); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// A schedule that a person made, changed or switched off stays as they left it.
// The routine is saved and the agent is told what was not changed and why.
func TestAnAgentLeavesAPersonsScheduleAlone(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*testing.T, *agentScheduleRig)
		reason  string
	}{
		"made by a person":   {func(t *testing.T, r *agentScheduleRig) { r.personPlans(t, true) }, "changed_by_person"},
		"paused by a person": {func(t *testing.T, r *agentScheduleRig) { r.personPlans(t, false) }, "switched_off"},
		"the agent's own, paused": {func(t *testing.T, r *agentScheduleRig) {
			r.personEdits(t, r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string), `{"enabled":false}`)
		}, "switched_off"},
		"the agent's own, renamed": {func(t *testing.T, r *agentScheduleRig) {
			r.personEdits(t, r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string), `{"name":"Mine now"}`)
		}, "changed_by_person"},
		"the agent's own, spread": {func(t *testing.T, r *agentScheduleRig) {
			r.personEdits(t, r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string), `{"spread_seconds":60}`)
		}, "changed_by_person"},
		"nobody knows whose": {func(t *testing.T, r *agentScheduleRig) {
			r.personPlans(t, true)
			mustExec(t, r.db, `UPDATE pipeline_schedules SET creator_kind=NULL, creator_user_id=NULL, creator_member_id=NULL, creator_setup_sha256=NULL`)
		}, "changed_by_person"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newAgentScheduleRig(t, "guided")
			c.prepare(t, r)
			before := r.rows(t)
			got := r.agentSaves(t, strings.Replace(plainRecipe, `\"x\"`, `\"y\"`, 1), every(5))
			if after := r.rows(t); after != before {
				t.Errorf("schedules\n%s\nwere\n%s", after, before)
			}
			if got["not_changed"] != c.reason || got["message"] == "" || got["message"] == nil {
				t.Errorf("the agent is told %v, want %s", got, c.reason)
			}
			var definition string
			mustScan(t, r.db, &definition, `SELECT definition_json FROM pipelines WHERE id=?`, r.r)
			if !strings.Contains(definition, `\"y\"`) {
				t.Errorf("the routine was not saved: %s", definition)
			}
		})
	}
}

// What nobody touched the agent keeps changing, and saving it as it is stays
// quiet.
func TestAnAgentChangesItsOwnSchedule(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	r.agentSaves(t, plainRecipe, every(10))
	for _, minutes := range []int{10, 5, 20} {
		if got := r.agentSaves(t, plainRecipe, every(minutes)); got["not_changed"] != nil || got["cron_expr"] != fmt.Sprintf("*/%d * * * *", minutes) || got["enabled"] != true {
			t.Errorf("every %d: %v", minutes, got)
		}
	}
	// From before agents recorded what they wrote.
	mustExec(t, r.db, `UPDATE pipeline_schedules SET creator_setup_sha256=NULL`)
	if got := r.agentSaves(t, plainRecipe, every(30)); got["not_changed"] != nil {
		t.Errorf("an older one: %v", got)
	}
}

// Switching off is never lost to an agent that saves at the same moment. The
// person may be told that the schedule changed meanwhile; then they try again.
func TestAPauseHoldsAgainstASimultaneousAgentSave(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	id := r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string)
	for i := 0; i < 15; i++ {
		mustExec(t, r.db, `UPDATE pipeline_schedules SET enabled=1`)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			code, answer := r.personTries(t, id, `{"enabled":false}`)
			for try := 0; try < 3 && code == http.StatusConflict; try++ {
				code, answer = r.personTries(t, id, `{"enabled":false}`)
			}
			if code != http.StatusOK {
				t.Errorf("round %d: switching off: %d %s", i, code, answer)
			}
		}()
		go func() {
			defer wg.Done()
			doInternalSave(t, r.h, strings.TrimSuffix(strings.TrimSpace(internalSaveBody(t, r.ws, "plain", r.crew, plainRecipe)), "}")+`,"trigger":`+every(5+i%2)+`}`)
		}()
		wg.Wait()
		var on int
		mustScan(t, r.db, &on, `SELECT enabled FROM pipeline_schedules WHERE id=?`, id)
		if on != 0 {
			t.Fatalf("round %d: the schedule runs although a person switched it off", i)
		}
	}
}

// A second schedule is no way around one that is switched off.
func TestAnAgentAddsNoScheduleBesideOneSwitchedOff(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	r.personPlans(t, false)
	before := r.rows(t)
	rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), `"code":"switched_off"`) || r.rows(t) != before {
		t.Errorf("%d %s", rr.Code, rr.Body)
	}
	mustExec(t, r.db, `UPDATE pipeline_schedules SET enabled=1`)
	if rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`); rr.Code != http.StatusCreated {
		t.Errorf("beside one that runs: %d %s", rr.Code, rr.Body)
	}
}

// An agent plans the routines of its own crew only, and the same goes for the
// routine a schedule asks before it starts.
func TestAnAgentPlansItsOwnCrewsRoutines(t *testing.T) {
	r := newAgentScheduleRig(t, "full")
	for slug, crew := range map[string]any{"foreign": r.other, "nobodys": nil} {
		mustExec(t, r.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash,author_crew_id,status) VALUES(?,?,?,?,?,'h',?,'active')`,
			"p-"+slug, r.ws, slug, slug, `{"dsl_version":"1.0","name":"r","agentless":true,"steps":[{"id":"t","type":"transform","transform":{"input":"\"x\"","expression":"."}}]}`, crew)
	}
	for name, body := range map[string]string{
		"another crew's":      `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"foreign"}`,
		"by id":               `{"cron_expr":"*/5 * * * *","target_pipeline_id":"p-foreign"}`,
		"no crew's":           `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"nobodys"}`,
		"asks another crew's": `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain","wake_pipeline_slug":"foreign"}`,
	} {
		rr := r.agentPlans(t, body)
		if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), `"code":"other_crew"`) || r.rows(t) != "" {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
		}
		mustExec(t, r.db, `DELETE FROM pipeline_schedules`)
	}
	if rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`); rr.Code != http.StatusCreated {
		t.Errorf("its own: %d %s", rr.Code, rr.Body)
	}
	// The routine it asks has moved to another crew since.
	mustExec(t, r.db, `UPDATE pipeline_schedules SET wake_pipeline_id='p-foreign'`)
	before := r.rows(t)
	if got := r.agentSaves(t, plainRecipe, every(10)); got["not_changed"] != "other_crew" || r.rows(t) != before {
		t.Errorf("a save beside a wake routine of another crew: %v", got)
	}
	// A person is not bound by the crew of the schedule's routine.
	req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"cron_expr":"*/5 * * * *","target_pipeline_slug":"foreign"}`)), r.user, r.ws, "OWNER")
	rr := httptest.NewRecorder()
	r.h.CreateSchedule(rr, req)
	if rr.Code != http.StatusCreated {
		t.Errorf("a person: %d %s", rr.Code, rr.Body)
	}
}

// What a person's schedule runs when an agent changes the routine under it: a
// version that needs no review runs, a pinned schedule stays with its version.
func TestARoutineChangedUnderAPersonsSchedule(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	id := r.personPlans(t, true)
	before := r.rows(t)
	if rr := doInternalSave(t, r.h, internalSaveBody(t, r.ws, "plain", r.crew, strings.Replace(plainRecipe, `\"x\"`, `\"y\"`, 1))); rr.Code != http.StatusCreated {
		t.Fatalf("a version without a risk: %d %s", rr.Code, rr.Body)
	}
	if after := r.rows(t); after != before {
		t.Errorf("schedules\n%s\nwere\n%s", after, before)
	}
	s, err := pipeline.NewScheduleStore(r.db).GetByID(t.Context(), id)
	if err != nil || s.TargetPipelineVersion != nil {
		t.Fatalf("%+v %v", s, err)
	}
	var head int
	mustScan(t, r.db, &head, `SELECT head_version FROM pipelines WHERE id=?`, r.r)
	if head != 2 {
		t.Errorf("the schedule runs version %d", head)
	}
	rr := doInternalSave(t, r.h, internalSaveBody(t, r.ws, "plain", r.crew, `{"dsl_version":"1.0","name":"r","egress_targets":["a.example.com"],"steps":[{"id":"h","type":"http","http":{"method":"GET","url":"https://a.example.com/"}}]}`))
	mustScan(t, r.db, &head, `SELECT head_version FROM pipelines WHERE id=?`, r.r)
	if head != 2 || r.rows(t) != before {
		t.Errorf("a version with a risk: %d %s, live version %d", rr.Code, rr.Body, head)
	}
}

// In a strict crew nothing an agent plans starts before a person switches it on,
// and what a person switched on stays as it was approved.
func TestAnAgentOfAStrictCrewPlansNothingByItself(t *testing.T) {
	r := newAgentScheduleRig(t, "strict")
	got := r.agentSaves(t, plainRecipe, every(10))
	if got["enabled"] == true || got["approval_required"] != true {
		t.Fatalf("a new schedule: %v", got)
	}
	id := got["schedule_id"].(string)
	state := func() (s string) {
		t.Helper()
		mustScan(t, r.db, &s, `SELECT cron_expr || ' ' || enabled || ' ' || COALESCE(activation, 'live') FROM pipeline_schedules`)
		return s
	}
	cards := func() (n int) {
		t.Helper()
		mustScan(t, r.db, &n, `SELECT COUNT(*) FROM inbox_items WHERE state != 'resolved' AND source_id = ?`, routineTriggerActivationInboxSource(r.ws, id))
		return n
	}
	if cards() != 1 {
		t.Errorf("%d cards ask a person", cards())
	}
	// The agent may still change what waits.
	if r.agentSaves(t, plainRecipe, every(5)); state() != "*/5 * * * * 0 draft" || cards() != 1 {
		t.Errorf("saved again: %s, %d cards", state(), cards())
	}
	rr := r.activates(t, id, r.cardRevision(t))
	if rr.Code != http.StatusOK || state() != "*/5 * * * * 1 live" {
		t.Fatalf("a person switches it on: %d %s, %s", rr.Code, rr.Body, state())
	}
	before := r.rows(t)
	if got := r.agentSaves(t, plainRecipe, every(5)); got["not_changed"] != nil || r.rows(t) != before {
		t.Errorf("saved as it is: %v", got)
	}
	for name, trigger := range map[string]string{
		"another time":     every(1),
		"another timezone": `{"kind":"schedule","cron":"*/5 * * * *","timezone":"Europe/Prague"}`,
		"other inputs":     `{"kind":"schedule","cron":"*/5 * * * *","inputs":{"a":"b"}}`,
		"another policy":   `{"kind":"schedule","cron":"*/5 * * * *","catchup_policy":"all"}`,
		"other failures":   `{"kind":"schedule","cron":"*/5 * * * *","max_consecutive_failures":50}`,
	} {
		if got := r.agentSaves(t, plainRecipe, trigger); got["not_changed"] != "needs_person" || r.rows(t) != before {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got := r.agentSaves(t, plainRecipe, `{"kind":"once","fire_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`); got["not_changed"] != "needs_person" || got["enabled"] == true {
		t.Errorf("a single start: %v", got)
	}
	if n := gateCountRows(t, r.db, `SELECT COUNT(*) FROM pending_runs`); n != 0 {
		t.Errorf("%d single starts wait", n)
	}
	if rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`); rr.Code != http.StatusForbidden || r.rows(t) != before {
		t.Errorf("the other door: %d %s", rr.Code, rr.Body)
	}
}

// The other levels follow the routine: it is live, so its schedule is.
func TestAnAgentsScheduleFollowsItsRoutine(t *testing.T) {
	for _, level := range []string{"guided", "trusted", "full"} {
		if got := newAgentScheduleRig(t, level).agentSaves(t, plainRecipe, every(10)); got["enabled"] != true || got["not_changed"] != nil {
			t.Errorf("%s: %v", level, got)
		}
	}
}

// An agent that builds a routine for another crew keeps the limits of its own.
func TestABuilderFromAStrictCrewPlansNothingByItself(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	mustExec(t, r.db, `UPDATE crews SET autonomy_level='strict' WHERE id=?`, r.other)
	for caller, want := range map[string]bool{r.other: false, r.crew: true} {
		mustExec(t, r.db, `DELETE FROM pipeline_schedules`)
		now := time.Now().UTC()
		_, s, err := r.h.store.SaveWithTrigger(t.Context(), pipeline.SaveInput{WorkspaceID: r.ws, Slug: "plain", Name: "plain", DefinitionJSON: plainRecipe, OwnerCrewID: &r.crew,
			Author: pipeline.AuthorMeta{CrewID: r.crew, Via: pipeline.AuthoredViaAgent}, LastTestRunAt: &now, LastTestRunPassed: true},
			&pipeline.TriggerInput{Kind: pipeline.TriggerKindSchedule, CronExpr: "*/5 * * * *", CreatorKind: pipeline.ScheduleCreatorAgent, Agent: &pipeline.ScheduleAgent{Crew: r.crew, Caller: caller}})
		if err != nil || s.Enabled != want {
			t.Errorf("from %s: %+v %v", caller, s, err)
		}
	}
}

// A draft that a person took over is not offered for approval again.
func TestAKeptDraftRaisesNoCard(t *testing.T) {
	r := newAgentScheduleRig(t, "strict")
	id := r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string)
	r.personEdits(t, id, `{"name":"Mine now"}`)
	mustExec(t, r.db, `DELETE FROM inbox_items`)
	if got := r.agentSaves(t, plainRecipe, every(5)); got["not_changed"] != "changed_by_person" {
		t.Errorf("%v", got)
	}
	if n := gateCountRows(t, r.db, `SELECT COUNT(*) FROM inbox_items`); n != 0 {
		t.Errorf("%d cards", n)
	}
}

// With a token that names no crew, a crew in the request proves nothing.
func TestAnAgentCannotClaimACrew(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	r.personPlans(t, true)
	mustExec(t, r.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash,status) SELECT 'p-free',workspace_id,'free','free',definition_json,definition_hash,'active' FROM pipelines WHERE id=?`, r.r)
	state := func() (out string) {
		mustScan(t, r.db, &out, `SELECT (SELECT group_concat(json_array(id, author_crew_id, definition_hash, head_version, status), char(10)) FROM (SELECT * FROM pipelines WHERE slug<>'free' ORDER BY id)) || (SELECT COUNT(*) FROM pending_runs)`)
		return out + r.rows(t)
	}
	before := state()
	ask := func(handler http.HandlerFunc, path, body, crew string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		handler(rr, boundInternalReq(http.MethodPost, path, body, r.ws, crew))
		return rr
	}
	once := `{"kind":"once","at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
	for name, c := range map[string]struct{ token, claims string }{
		"no crew anywhere":                {"", ""},
		"a crew claimed beside no crew":   {"", r.crew},
		"another crew claimed":            {"", r.other},
		"another crew than the token's":   {r.other, r.crew},
		"the token's, and not its rights": {r.other, ""},
	} {
		for _, trigger := range []string{every(10), once} {
			body := strings.TrimSuffix(strings.TrimSpace(internalSaveBody(t, r.ws, "plain", c.claims, plainRecipe)), "}") + `,"trigger":` + trigger + `}`
			if rr := ask(r.h.InternalSave, "/", body, c.token); rr.Code != http.StatusForbidden {
				t.Errorf("%s: save %d %s", name, rr.Code, rr.Body)
			}
		}
		if rr := ask(r.a.CreateSchedule, "/?workspace_id="+r.ws+"&crew_id="+c.claims, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`, c.token); rr.Code != http.StatusForbidden {
			t.Errorf("%s: schedule %d %s", name, rr.Code, rr.Body)
		}
	}
	if after := state(); after != before {
		t.Errorf("before %s\nafter  %s", before, after)
	}
	// An agent without a crew plans a routine without one.
	if rr := ask(r.a.CreateSchedule, "/?workspace_id="+r.ws, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"free"}`, ""); rr.Code != http.StatusCreated {
		t.Errorf("a routine without a crew: %d %s", rr.Code, rr.Body)
	}
}

// The store asks too: the routine may change hands after the handler looked.
func TestTheTransactionKnowsWhoseRoutineItIs(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	none, now := "", time.Now().UTC()
	in := pipeline.SaveInput{WorkspaceID: r.ws, Slug: "plain", Name: "plain", DefinitionJSON: plainRecipe, OwnerCrewID: &none,
		Author: pipeline.AuthorMeta{UserID: r.user, Via: pipeline.AuthoredViaUser}, LastTestRunAt: &now, LastTestRunPassed: true}
	if _, _, err := r.h.store.SaveWithTrigger(t.Context(), in, nil); !errors.Is(err, pipeline.ErrOwnerCrewMismatch) {
		t.Errorf("a routine of a crew replaced by an agent without one: %v", err)
	}
	in.OwnerCrewID, in.Author.CrewID = nil, r.crew
	for name, trigger := range map[string]pipeline.TriggerInput{
		"schedule": {Kind: pipeline.TriggerKindSchedule, CronExpr: "*/5 * * * *"},
		"once":     {Kind: pipeline.TriggerKindOnce, FireAt: now.Add(time.Hour)},
	} {
		trigger.CreatorKind, trigger.Agent = pipeline.ScheduleCreatorAgent, &pipeline.ScheduleAgent{Crew: ""}
		if _, _, err := r.h.store.SaveWithTrigger(t.Context(), in, &trigger); err != nil || trigger.Kept == nil || trigger.Kept.Reason != pipeline.ScheduleKeptOtherCrew {
			t.Errorf("%s: %+v %v", name, trigger.Kept, err)
		}
		if n := gateCountRows(t, r.db, `SELECT (SELECT COUNT(*) FROM pipeline_schedules)+(SELECT COUNT(*) FROM pending_runs)`); n != 0 {
			t.Errorf("%s: %d planned", name, n)
		}
	}
}

// A person's edit holds even for a schedule from before agents recorded theirs,
// and when the person puts the old value back.
func TestAPersonsEditIsRemembered(t *testing.T) {
	for name, edits := range map[string][]string{
		"renamed":            {`{"name":"Mine now"}`},
		"renamed and back":   {`{"name":"Mine now"}`, `{"name":"plain"}`},
		"paused and resumed": {`{"enabled":false}`, `{"enabled":true}`},
	} {
		for _, old := range []bool{true, false} {
			r := newAgentScheduleRig(t, "guided")
			id := r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string)
			mustExec(t, r.db, `UPDATE pipeline_schedules SET name='plain'`)
			if old {
				mustExec(t, r.db, `UPDATE pipeline_schedules SET creator_setup_sha256=NULL`)
			} else {
				r.agentSaves(t, plainRecipe, every(10))
			}
			for _, e := range edits {
				r.personEdits(t, id, e)
			}
			before := r.rows(t)
			if got := r.agentSaves(t, plainRecipe, every(5)); got["not_changed"] != "changed_by_person" || r.rows(t) != before {
				t.Errorf("%s, from before: %v: %v\n%s\n%s", name, old, got, before, r.rows(t))
			}
			// The person does not vouch for what the schedule runs.
			var kind, user string
			if err := r.db.QueryRow(`SELECT creator_kind, COALESCE(creator_user_id,'') FROM pipeline_schedules`).Scan(&kind, &user); err != nil || kind != "agent" || user != "" {
				t.Errorf("%s: creator %s %s (%v)", name, kind, user, err)
			}
		}
	}
}

func TestAnAgentDoesNotRestoreADeletedSchedule(t *testing.T) {
	for name, byPerson := range map[string]bool{"the agent's": false, "a person's": true} {
		t.Run(name, func(t *testing.T) {
			r := newAgentScheduleRig(t, "guided")
			var id string
			if byPerson {
				id = r.personPlans(t, true)
			} else {
				id = r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string)
			}
			remove := func(id string) {
				req := withWorkspaceUser(httptest.NewRequest(http.MethodDelete, "/", nil), r.user, r.ws, "OWNER")
				req.SetPathValue("scheduleId", id)
				rr := httptest.NewRecorder()
				if r.h.DeleteSchedule(rr, req); rr.Code/100 != 2 {
					t.Fatalf("delete: %d %s", rr.Code, rr.Body)
				}
			}
			refused := func(when string) {
				t.Helper()
				before := r.rows(t)
				if got := r.agentSaves(t, plainRecipe, every(10)); got["not_changed"] != "deleted_by_person" {
					t.Errorf("%s, save: %v", when, got)
				}
				if rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "deleted_by_person") {
					t.Errorf("%s, plan: %d %s", when, rr.Code, rr.Body)
				}
				if r.rows(t) != before {
					t.Errorf("%s: the schedules changed", when)
				}
			}
			remove(id)
			refused("deleted")
			id = r.personPlans(t, true)
			if rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`); rr.Code != http.StatusCreated {
				t.Errorf("a person planned it again: %d %s", rr.Code, rr.Body)
			}
			remove(id)
			refused("deleted again")
		})
	}
}

// cardRevision is the revision on the inbox card that asks for an activation.
func (r *agentScheduleRig) cardRevision(t *testing.T) (revision string) {
	t.Helper()
	mustScan(t, r.db, &revision, `SELECT json_extract(payload_json, '$.revision') FROM inbox_items WHERE state != 'resolved' AND source_id LIKE 'routinetrigger:%'`)
	return revision
}

func (r *agentScheduleRig) activates(t *testing.T, id, revision string) *httptest.ResponseRecorder {
	t.Helper()
	req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"revision":"`+revision+`"}`)), r.user, r.ws, "OWNER")
	req.SetPathValue("scheduleId", id)
	rr := httptest.NewRecorder()
	r.h.ActivateSchedule(rr, req)
	return rr
}

const otherRecipe = `{"dsl_version":"1.0","name":"r","steps":[{"id":"t","type":"transform","transform":{"input":"\"y\"","expression":"."}}]}`

// A person activates what the card showed them, not what an agent put there in
// the meantime: neither another schedule nor another version of the routine.
func TestActivationIsForWhatThePersonSaw(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *agentScheduleRig){
		"the schedule": func(t *testing.T, r *agentScheduleRig) { r.agentSaves(t, plainRecipe, every(1)) },
		"the routine":  func(t *testing.T, r *agentScheduleRig) { r.agentSaves(t, otherRecipe, every(10)) },
		"only the text": func(t *testing.T, r *agentScheduleRig) {
			doInternalSave(t, r.h, internalSaveBody(t, r.ws, "plain", r.crew, otherRecipe))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newAgentScheduleRig(t, "strict")
			id := r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string)
			seen := r.cardRevision(t)
			change(t, r)
			if n := gateCountRows(t, r.db, `SELECT COUNT(*) FROM inbox_items WHERE source_id LIKE 'routinepinned:%'`); n != 0 {
				t.Errorf("%d notices for a schedule that only waits", n)
			}
			before := r.rows(t)
			for _, revision := range []string{seen, ""} {
				if rr := r.activates(t, id, revision); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "draft_changed") || r.rows(t) != before {
					t.Fatalf("activated: %d %s", rr.Code, rr.Body)
				}
			}
			now := r.cardRevision(t)
			if now == seen {
				t.Error("the card still shows what was there before")
			}
			// The list names the same revision.
			list := httptest.NewRecorder()
			r.h.ListSchedules(list, withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), r.user, r.ws, "OWNER"))
			if !strings.Contains(list.Body.String(), `"activation_revision":"`+now+`"`) {
				t.Errorf("list: %s", list.Body)
			}
			if rr := r.activates(t, id, now); rr.Code != http.StatusOK {
				t.Errorf("after another look: %d %s", rr.Code, rr.Body)
			}
		})
	}
}

// In a strict crew an agent's new version does not reach the schedules that a
// person agreed to, with a trigger in the save or without one.
func TestAStrictCrewsSchedulesKeepTheirVersion(t *testing.T) {
	version := func(t *testing.T, r *agentScheduleRig) (v int) {
		t.Helper()
		mustScan(t, r.db, &v, `SELECT COALESCE(target_pipeline_version, 0) FROM pipeline_schedules`)
		return v
	}
	save := func(t *testing.T, r *agentScheduleRig, recipe string) *httptest.ResponseRecorder {
		t.Helper()
		return doInternalSave(t, r.h, internalSaveBody(t, r.ws, "plain", r.crew, recipe))
	}
	for level, want := range map[string]int{"strict": 1, "guided": 0} {
		for _, enabled := range []bool{true, false} {
			r := newAgentScheduleRig(t, level)
			r.personPlans(t, enabled)
			if save(t, r, plainRecipe); version(t, r) != 0 {
				t.Errorf("%s: pinned by a save that changed nothing", level)
			}
			rr := save(t, r, otherRecipe)
			if rr.Code != http.StatusCreated || version(t, r) != want || strings.Contains(rr.Body.String(), "pinned_schedules") != (want == 1) {
				t.Errorf("%s, on: %v: version %d, %d %s", level, enabled, version(t, r), rr.Code, rr.Body)
			}
			if n := gateCountRows(t, r.db, `SELECT COUNT(*) FROM inbox_items WHERE source_id LIKE 'routinepinned:%' AND target_role='MANAGER'`); n != want {
				t.Errorf("%s: %d notices", level, n)
			}
		}
	}
	t.Run("the agent's own, after a person activated it", func(t *testing.T) {
		r := newAgentScheduleRig(t, "strict")
		id := r.agentSaves(t, plainRecipe, every(10))["schedule_id"].(string)
		if rr := r.activates(t, id, r.cardRevision(t)); rr.Code != http.StatusOK {
			t.Fatalf("activate: %d %s", rr.Code, rr.Body)
		}
		if got := r.agentSaves(t, otherRecipe, every(10)); got["not_changed"] != nil || version(t, r) != 1 {
			t.Errorf("version %d, %v", version(t, r), got)
		}
	})
	t.Run("a wake routine", func(t *testing.T) {
		r := newAgentScheduleRig(t, "strict")
		id := r.personPlans(t, true)
		mustExec(t, r.db, `UPDATE pipeline_schedules SET wake_pipeline_id=target_pipeline_id, target_pipeline_version=1 WHERE id=?`, id)
		if rr := save(t, r, otherRecipe); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "routine_needs_review") {
			t.Errorf("%d %s", rr.Code, rr.Body)
		}
		if n := gateCountRows(t, r.db, `SELECT COUNT(*) FROM pipeline_versions`); n != 1 {
			t.Errorf("%d versions", n)
		}
	})
}

// The crew becomes strict after the request passed the first check.
func TestASchedulesTransactionReadsTheLevel(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	r.a.SetAutonomyGate(nil, nil) // It answers what the crew was, not what it is.
	mustExec(t, r.db, `UPDATE crews SET autonomy_level='strict' WHERE id=?`, r.crew)
	if rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "needs_person") || r.rows(t) != "" {
		t.Errorf("%d %s\n%s", rr.Code, rr.Body, r.rows(t))
	}
}

// The times come from Go, from SQLite's own datetime() and from backups.
func TestOnlyALaterPlanOfAPersonLiftsADeletion(t *testing.T) {
	for name, c := range map[string]struct {
		deleted, made, kind string
		allowed             bool
	}{
		"later, both by Go":              {"2026-12-25T09:00:00.000000000Z", "2026-12-25T09:00:00.000000001Z", "human", true},
		"earlier, both by Go":            {"2026-12-25T09:00:00.000000001Z", "2026-12-25T09:00:00.000000000Z", "human", false},
		"the same moment":                {"2026-12-25T09:00:00.000000000Z", "2026-12-25T09:00:00.000000000Z", "human", false},
		"later, made by SQLite":          {"2026-12-25T09:00:00.000000000Z", "2026-12-25 18:00:00.000", "human", true},
		"earlier, made by SQLite":        {"2026-12-25T18:00:00.000000000Z", "2026-12-25 09:00:00.000", "human", false},
		"later, deleted by SQLite":       {"2026-12-25 09:00:00", "2026-12-25T18:00:00.000000000Z", "human", true},
		"earlier, deleted by SQLite":     {"2026-12-25 18:00:00", "2026-12-25T09:00:00.000000000Z", "human", false},
		"the same second, one is coarse": {"2026-12-25 09:00:00", "2026-12-25T09:00:00.500000000Z", "human", false},
		"the same second, both fine":     {"2026-12-25T09:00:00.200000000Z", "2026-12-25T09:00:00.500000000Z", "human", true},
		"another zone":                   {"2026-12-25T09:00:00Z", "2026-12-25T09:30:00+01:00", "human", false},
		"made by an agent":               {"2026-12-25T09:00:00.000000000Z", "2026-12-25T18:00:00.000000000Z", "agent", false},
		"nobody knows who made it":       {"2026-12-25T09:00:00.000000000Z", "2026-12-25T18:00:00.000000000Z", "", false},
		"an empty deletion":              {"", "2026-12-25T18:00:00.000000000Z", "human", false},
		"an unreadable deletion":         {"yesterday", "2026-12-25T18:00:00.000000000Z", "human", false},
		"an unreadable plan":             {"2026-12-25T09:00:00.000000000Z", "today", "human", false},
	} {
		r := newAgentScheduleRig(t, "guided")
		gone, made := r.personPlans(t, false), r.personPlans(t, true)
		mustExec(t, r.db, `UPDATE pipeline_schedules SET created_at='2026-12-01T00:00:00.000000000Z', deleted_at=? WHERE id=?`, c.deleted, gone)
		mustExec(t, r.db, `UPDATE pipeline_schedules SET created_at=? WHERE id=?`, c.made, made)
		if c.kind != "human" {
			mustExec(t, r.db, `UPDATE pipeline_schedules SET creator_kind=NULLIF(?,''), creator_user_id=NULL, creator_member_id=NULL WHERE id=?`, c.kind, made)
		}
		rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`)
		if (rr.Code == http.StatusCreated) != c.allowed || !c.allowed && !strings.Contains(rr.Body.String(), "deleted_by_person") {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
	// The deleted row itself lifts nothing, even when it was made at that moment.
	r := newAgentScheduleRig(t, "guided")
	r.personPlans(t, false)
	mustExec(t, r.db, `UPDATE pipeline_schedules SET created_at='2026-12-25T09:00:00Z', deleted_at='2026-12-25T09:00:00Z'`)
	if rr := r.agentPlans(t, `{"cron_expr":"*/5 * * * *","target_pipeline_slug":"plain"}`); rr.Code != http.StatusConflict {
		t.Errorf("the deleted row: %d %s", rr.Code, rr.Body)
	}
}

// Moving a crew's integrations renews what people vouched for and leaves what
// is recorded for an agent's schedule alone.
func TestCarrySetupsIsForPeoplesSchedules(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	person := r.personPlans(t, true)
	var setup string
	mustScan(t, r.db, &setup, `SELECT creator_setup_sha256 FROM pipeline_schedules WHERE id=?`, person)
	if setup == "" {
		t.Fatal("nobody vouches for the person's schedule")
	}
	// The worst case: an agent's row that holds just what a person's would.
	mustExec(t, r.db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,creator_kind,creator_setup_sha256) VALUES('of-agent',?,'a',?,'0 9 * * *','agent',?)`, r.ws, r.r, setup)
	tx, err := r.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	carry, err := pipeline.CarrySetups(t.Context(), tx, r.ws, r.crew)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE pipelines SET definition_hash='moved' WHERE id=?`, r.r); err != nil {
		t.Fatal(err)
	}
	if err := carry(); err != nil {
		t.Fatal(err)
	}
	for id, renewed := range map[string]bool{person: true, "of-agent": false} {
		var now string
		if err := tx.QueryRow(`SELECT creator_setup_sha256 FROM pipeline_schedules WHERE id=?`, id).Scan(&now); err != nil || (now != setup) != renewed {
			t.Errorf("%s: %s, was %s (%v)", id, now, setup, err)
		}
	}
}

func callRecipe(steps string) string {
	return `{"dsl_version":"1.0","name":"r","steps":[{"id":"t","type":"transform","transform":{"input":"\"x\"","expression":"."}}` + steps + `]}`
}

func callStep(slug string) string {
	return `,{"id":"c` + slug + `","type":"call_pipeline","pipeline_slug":"` + slug + `"}`
}

// personSaves is a routine a person saves for a crew.
func (r *agentScheduleRig) personSaves(t *testing.T, slug, crew, recipe string) *pipeline.Pipeline {
	t.Helper()
	now := time.Now().UTC()
	p, err := r.h.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: r.ws, Slug: slug, Name: slug, DefinitionJSON: recipe,
		Author: pipeline.AuthorMeta{CrewID: crew, UserID: r.user, Via: pipeline.AuthoredViaUser}, LastTestRunAt: &now, LastTestRunPassed: true})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// What a strict crew's schedule runs besides its own routine has no version to
// keep, so no agent changes it: called at any depth, the check before a start,
// or one of these that a person deleted. The crew of the schedule decides, not
// the one that saves.
func TestAnAgentDoesNotChangeWhatAStrictScheduleCalls(t *testing.T) {
	foreach := `,{"id":"f","type":"foreach","foreach":{"items":"[1]","as":"i","steps":[{"id":"in","type":"call_pipeline","pipeline_slug":"helper"}]}}`
	wake := func(t *testing.T, r *agentScheduleRig, recipe string) {
		w := r.personSaves(t, "helper", r.other, recipe)
		mustExec(t, r.db, `UPDATE pipeline_schedules SET wake_pipeline_id=?`, w.ID)
	}
	gone := func(t *testing.T, r *agentScheduleRig, slug string) {
		p, err := r.h.store.GetBySlug(t.Context(), r.ws, slug)
		if err == nil {
			err = r.h.store.SoftDelete(t.Context(), p.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		set     func(*testing.T, *agentScheduleRig)
		refused bool
	}{
		"called": {func(t *testing.T, r *agentScheduleRig) {
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
		}, true},
		"called through another, in a circle": {func(t *testing.T, r *agentScheduleRig) {
			r.personSaves(t, "between", r.other, callRecipe(callStep("again")+callStep("helper")))
			r.personSaves(t, "again", r.other, callRecipe(callStep("between")))
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("between")))
		}, true},
		"called in a loop": {func(t *testing.T, r *agentScheduleRig) {
			p := r.personSaves(t, "plain", r.crew, callRecipe(""))
			mustExec(t, r.db, `UPDATE pipelines SET definition_json=? WHERE id=?`, callRecipe(foreach), p.ID)
		}, true},
		"called by the pinned version": {func(t *testing.T, r *agentScheduleRig) {
			p := r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
			mustExec(t, r.db, `UPDATE pipeline_schedules SET target_pipeline_version=(SELECT head_version FROM pipelines WHERE id=?)`, p.ID)
			r.personSaves(t, "plain", r.crew, plainRecipe)
		}, true},
		"called only by a newer version than the pinned one": {func(t *testing.T, r *agentScheduleRig) {
			mustExec(t, r.db, `UPDATE pipeline_schedules SET target_pipeline_version=1`)
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
		}, false},
		"wakes": {func(t *testing.T, r *agentScheduleRig) { wake(t, r, plainRecipe) }, true},
		"called by the wake routine": {func(t *testing.T, r *agentScheduleRig) {
			w := r.personSaves(t, "gate", r.other, callRecipe(callStep("helper")))
			mustExec(t, r.db, `UPDATE pipeline_schedules SET wake_pipeline_id=?`, w.ID)
		}, true},
		"a deleted wake routine":           {func(t *testing.T, r *agentScheduleRig) { wake(t, r, plainRecipe); gone(t, r, "helper") }, true},
		"a deleted one with the same text": {func(t *testing.T, r *agentScheduleRig) { wake(t, r, otherRecipe); gone(t, r, "helper") }, true},
		"a deleted called one": {func(t *testing.T, r *agentScheduleRig) {
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
			gone(t, r, "helper")
		}, true},
		"called and never there": {func(t *testing.T, r *agentScheduleRig) {
			mustExec(t, r.db, `DELETE FROM pipeline_versions WHERE pipeline_id=(SELECT id FROM pipelines WHERE slug='helper')`)
			mustExec(t, r.db, `DELETE FROM pipelines WHERE slug='helper'`)
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
		}, true},
		"not called": {func(*testing.T, *agentScheduleRig) {}, false},
		"the schedule only waits": {func(t *testing.T, r *agentScheduleRig) {
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
			mustExec(t, r.db, `UPDATE pipeline_schedules SET activation='draft', enabled=0`)
		}, false},
		"the schedule is deleted": {func(t *testing.T, r *agentScheduleRig) {
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
			mustExec(t, r.db, `UPDATE pipeline_schedules SET deleted_at='2026-12-25T09:00:00Z'`)
		}, false},
		"only the saving crew is strict": {func(t *testing.T, r *agentScheduleRig) {
			r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
			mustExec(t, r.db, `UPDATE crews SET autonomy_level=CASE id WHEN ? THEN 'strict' ELSE 'guided' END`, r.other)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newAgentScheduleRig(t, "strict")
			r.personSaves(t, "helper", r.other, plainRecipe)
			r.personPlans(t, true)
			c.set(t, r)
			state := func() (out string) {
				mustScan(t, r.db, &out, `SELECT (SELECT json_group_array(json_array(slug, definition_json, head_version, deleted_at, author_crew_id)) FROM pipelines) || (SELECT COUNT(*) FROM pipeline_versions)`)
				return out + r.rows(t)
			}
			before := state()
			rr := doInternalSave(t, r.h, internalSaveBody(t, r.ws, "helper", r.other, otherRecipe))
			if c.refused && (rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "routine_needs_review") || state() != before) {
				t.Errorf("%d %s", rr.Code, rr.Body)
			}
			if !c.refused && rr.Code != http.StatusCreated {
				t.Errorf("%d %s", rr.Code, rr.Body)
			}
		})
	}
}

// The revision covers every version the schedule would start and what it may do.
func TestTheRevisionOfADraftCoversWhatItRuns(t *testing.T) {
	r := newAgentScheduleRig(t, "guided")
	id := r.personPlans(t, false)
	r.personSaves(t, "deep", r.crew, plainRecipe)
	r.personSaves(t, "helper", r.crew, callRecipe(callStep("deep")))
	gate := r.personSaves(t, "gate", r.crew, plainRecipe)
	r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
	mustExec(t, r.db, `UPDATE pipeline_schedules SET activation='draft', wake_pipeline_id=?`, gate.ID)
	revision := func() string {
		t.Helper()
		review, err := pipeline.NewScheduleStore(r.db).ReviewDraft(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return review.Revision
	}
	last := revision()
	if revision() != last {
		t.Fatal("the revision changes by itself")
	}
	changes := func(want bool, what, q string, args ...any) {
		t.Helper()
		mustExec(t, r.db, q, args...)
		now := revision()
		if (now != last) != want {
			t.Errorf("%s: changed %v", what, now != last)
		}
		last = now
	}
	for _, slug := range []string{"plain", "gate", "helper", "deep"} {
		changes(true, slug+"'s version", `UPDATE pipelines SET head_version=head_version+1 WHERE slug=?`, slug)
		changes(true, slug+"'s text", `UPDATE pipelines SET definition_hash='other' WHERE slug=?`, slug)
		changes(true, slug+"'s authority", `UPDATE pipelines SET publication_authority_fingerprint='bounded' WHERE slug=?`, slug)
	}
	changes(true, "the pin", `UPDATE pipeline_schedules SET target_pipeline_version=1`)
	changes(false, "a newer version than the pinned one", `UPDATE pipelines SET head_version=9 WHERE slug='plain'`)
	changes(false, "the run counter", `UPDATE pipelines SET invocation_count=7`)
}

// The agent a routine acts for is the routine's, so neither the same text nor a
// pinned version keeps it. No agent changes it for a schedule of a strict crew.
func TestAnAgentDoesNotChangeWhoAStrictScheduleActsFor(t *testing.T) {
	setup := func(t *testing.T, level string) *agentScheduleRig {
		r := newAgentScheduleRig(t, level)
		for _, id := range []string{"ag-first", "ag-second"} {
			mustExec(t, r.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,?,?,?,?)`, id, r.ws, r.crew, id, id)
		}
		mustExec(t, r.db, `UPDATE pipelines SET author_agent_id='ag-first' WHERE id=?`, r.r)
		return r
	}
	save := func(r *agentScheduleRig, slug, agent, recipe string) error {
		now := time.Now().UTC()
		_, err := r.h.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: r.ws, Slug: slug, Name: slug, DefinitionJSON: recipe, OwnerCrewID: &r.crew,
			Author: pipeline.AuthorMeta{CrewID: r.crew, AgentID: agent, Via: pipeline.AuthoredViaAgent}, LastTestRunAt: &now, LastTestRunPassed: true,
			Agent: &pipeline.ScheduleAgent{Crew: r.crew, Caller: r.crew}})
		return err
	}
	for name, plan := range map[string]string{
		"unpinned": `UPDATE pipeline_schedules SET name='x'`,
		"pinned":   `UPDATE pipeline_schedules SET target_pipeline_version=1`,
	} {
		for _, recipe := range []string{plainRecipe, otherRecipe} {
			r := setup(t, "strict")
			r.personPlans(t, true)
			mustExec(t, r.db, plan)
			before := r.rows(t)
			if err := save(r, "plain", "ag-second", recipe); !errors.Is(err, pipeline.ErrRoutinePlanned) || r.rows(t) != before {
				t.Errorf("%s, another agent: %v", name, err)
			}
			for _, same := range []string{"ag-first", ""} {
				if err := save(r, "plain", same, recipe); err != nil {
					t.Errorf("%s, agent %q: %v", name, same, err)
				}
			}
			var acts string
			if mustScan(t, r.db, &acts, `SELECT author_agent_id FROM pipelines WHERE id=?`, r.r); acts != "ag-first" {
				t.Errorf("%s: acts for %s", name, acts)
			}
		}
	}
	t.Run("a wake or a called routine", func(t *testing.T) {
		for _, how := range []string{`UPDATE pipeline_schedules SET wake_pipeline_id=(SELECT id FROM pipelines WHERE slug='helper')`, ``} {
			r := setup(t, "strict")
			r.personSaves(t, "helper", r.crew, plainRecipe)
			mustExec(t, r.db, `UPDATE pipelines SET author_agent_id='ag-first' WHERE slug='helper'`)
			r.personPlans(t, true)
			if how != "" {
				mustExec(t, r.db, how)
			} else {
				r.personSaves(t, "plain", r.crew, callRecipe(callStep("helper")))
			}
			if err := save(r, "helper", "ag-second", plainRecipe); !errors.Is(err, pipeline.ErrRoutinePlanned) {
				t.Errorf("%q: %v", how, err)
			}
			if err := save(r, "helper", "ag-first", plainRecipe); err != nil {
				t.Errorf("%q, nothing changes: %v", how, err)
			}
		}
	})
	t.Run("a bounded publication", func(t *testing.T) {
		r := setup(t, "strict")
		r.personPlans(t, true)
		mustExec(t, r.db, `UPDATE pipelines SET publication_authority_fingerprint=? WHERE id=?`, strings.Repeat("b", 64), r.r)
		if err := save(r, "plain", "ag-first", plainRecipe); !errors.Is(err, pipeline.ErrRoutinePlanned) {
			t.Error(err)
		}
	})
	r := setup(t, "guided")
	r.personPlans(t, true)
	if err := save(r, "plain", "ag-second", plainRecipe); err != nil {
		t.Errorf("a crew that is not strict: %v", err)
	}
}

func TestStrictWaitingOccurrenceSurvivesSchedulePatch(t *testing.T) {
	r := newAgentScheduleRig(t, "strict")
	id := r.personPlans(t, true)
	pending := pipeline.NewPendingRunStore(r.db)
	now := time.Now().UTC()
	_, _, err := pending.Enqueue(t.Context(), pipeline.PendingRun{
		ID: "waiting", WorkspaceID: r.ws, PipelineID: r.r, PipelineSlug: "plain",
		TriggeredVia: pipeline.TriggeredViaSchedule, TriggeredByID: id,
		FireAt: now, DueAt: &now, RunID: "waiting-run", ReasonCode: "routine_capacity",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.personEdits(t, id, `{"target_pipeline_version":1}`)
	if _, pin := storedPlan(t, r.h, id); pin == nil || *pin != 1 {
		t.Fatal("PATCH did not pin the schedule")
	}
	changed := strings.Replace(plainRecipe, `\"x\"`, `\"y\"`, 1)
	if rr := doInternalSave(t, r.h, internalSaveBody(t, r.ws, "plain", r.crew, changed)); rr.Code != http.StatusCreated {
		t.Fatalf("agent save: HTTP %d", rr.Code)
	}
	var head int
	mustScan(t, r.db, &head, `SELECT head_version FROM pipelines WHERE id=?`, r.r)
	row, err := pending.Get(t.Context(), r.ws, "waiting")
	if err != nil || row == nil || row.PinnedVersion == nil || *row.PinnedVersion != 1 || head != 2 {
		t.Fatalf("want waiting v1 and live v2, got head %d, lookup error %v", head, err)
	}
}

// The same save through the agents' route, with a start that something else has
// already queued without a version.
func TestStrictWaitingStartKeepsItsVersion(t *testing.T) {
	for _, via := range []pipeline.TriggeredVia{pipeline.TriggeredViaAutomation, pipeline.TriggeredViaWebhook, pipeline.TriggeredViaManual} {
		t.Run(string(via), func(t *testing.T) {
			r := newAgentScheduleRig(t, "strict")
			pending := pipeline.NewPendingRunStore(r.db)
			if _, _, err := pending.Enqueue(t.Context(), pipeline.PendingRun{
				ID: "waiting", WorkspaceID: r.ws, PipelineID: r.r, PipelineSlug: "plain", TriggeredVia: via, FireAt: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(plainRecipe, `\"x\"`, `\"y\"`, 1)
			if rr := doInternalSave(t, r.h, internalSaveBody(t, r.ws, "plain", r.crew, changed)); rr.Code != http.StatusCreated {
				t.Fatalf("agent save: HTTP %d", rr.Code)
			}
			var head int
			mustScan(t, r.db, &head, `SELECT head_version FROM pipelines WHERE id=?`, r.r)
			row, err := pending.Get(t.Context(), r.ws, "waiting")
			if err != nil || row == nil || head != 2 {
				t.Fatalf("live version %d, lookup error %v", head, err)
			}
			if row.PinnedVersion == nil || *row.PinnedVersion != 1 {
				t.Fatal("the accepted start would run the agent's new version")
			}
		})
	}
}
