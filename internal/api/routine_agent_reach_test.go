package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// What an agent can do with a routine that needs a person's review: not run it,
// not run it through a harmless routine of its own, and once it is live, not
// change it or its schedule by saving it again.
func TestAnAgentReachesAReviewedRoutineNoOtherWay(t *testing.T) {
	const (
		risky = `{"dsl_version":"1.0","name":"r","egress_targets":["a.example.com"],"steps":[{"id":"t","type":"transform","transform":{"input":"\"risky ran\"","expression":"."}}]}`
		calls = `{"dsl_version":"1.0","name":"c","steps":[{"id":"c","type":"call_pipeline","pipeline_slug":"risky"}]}`
	)
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	h.SetRunner(pipelineAgentRunnerStub{})
	h.SetScheduleStore(pipeline.NewScheduleStore(h.db))
	crew := seedCrewRow(t, h.db, "crew_reach", ws, "Eng", "eng")
	mustExec(t, h.db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('ag_reach',?,?,'A','a')`, crew, ws)
	for slug, def := range map[string]string{"risky": risky, "caller": calls} {
		if rr := doInternalSave(t, h, internalSaveBody(t, ws, slug, crew, def)); rr.Code != http.StatusCreated {
			t.Fatalf("save %s: %d %s", slug, rr.Code, rr.Body)
		}
	}
	if got := routineStatus(t, h, ws, "risky") + " " + routineStatus(t, h, ws, "caller"); got != "proposed active" {
		t.Fatalf("risky and caller are %q, want the risky one proposed and the caller active", got)
	}
	run := func(slug string) (int, string) {
		body, _ := json.Marshal(map[string]any{"workspace_id": ws, "slug": slug, "invoking_crew_id": crew, "invoking_agent_id": "ag_reach"})
		rr := httptest.NewRecorder()
		h.InternalRun(rr, httptest.NewRequest("POST", "/api/v1/internal/pipelines/run", strings.NewReader(string(body))))
		return rr.Code, rr.Body.String()
	}
	if code, body := run("risky"); code != http.StatusConflict {
		t.Errorf("a proposal run by the agent: %d %s", code, body)
	}
	if _, body := run("caller"); !strings.Contains(body, "FAILED") || strings.Contains(body, "risky ran") {
		t.Errorf("a proposal called by the agent's routine: %s", body)
	}

	req := withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(`{}`)), user, ws, "OWNER")
	req.SetPathValue("slug", "risky")
	rr := httptest.NewRecorder()
	if h.Approve(rr, req); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body)
	}
	// The approval was for the routine, so its caller runs now.
	if _, body := run("caller"); !strings.Contains(body, "risky ran") {
		t.Errorf("the approved routine called: %s", body)
	}

	var id string
	if err := h.db.QueryRow(`SELECT id FROM pipelines WHERE slug='risky'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	set, err := pipeline.NewScheduleStore(h.db).SaveValidated(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: ws, Name: "weekly", TargetPipelineID: id,
		CronExpr: "0 3 * * 1", CreatorKind: pipeline.ScheduleCreatorHuman, CreatorUserID: user})
	if err != nil {
		t.Fatal(err)
	}
	for name, def := range map[string]string{"same content": risky, "harmless content": strings.Replace(risky, `"egress_targets":["a.example.com"],`, "", 1)} {
		rr := doInternalSave(t, h, internalSaveBodyWithTrigger(t, ws, "risky", crew, def, `{"kind":"schedule","cron":"*/5 * * * *"}`, ""))
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "routine_needs_review") {
			t.Errorf("%s with a schedule: %d %s", name, rr.Code, rr.Body)
		}
	}
	var cron string
	var enabled, count int
	if err := h.db.QueryRow(`SELECT cron_expr, enabled, (SELECT COUNT(*) FROM pipeline_schedules) FROM pipeline_schedules WHERE id=?`, set.ID).Scan(&cron, &enabled, &count); err != nil || cron != "0 3 * * 1" || enabled != 0 || count != 1 {
		t.Errorf("the schedule is now %q, enabled %d, of %d (%v)", cron, enabled, count, err)
	}
}
