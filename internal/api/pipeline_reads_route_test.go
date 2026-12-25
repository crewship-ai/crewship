package api

import (
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Listing routine drafts takes the create role and stays in one workspace.
func TestListPipelineDraftsRoute(t *testing.T) {
	f := newInstanceFixture(t) // boss: OWNER of ws-old; carol: OWNER of ws-new
	carol := mintTokenFor(t, f.db, "carol", "draftlistcarol0000000000000")
	seedInstanceUser(t, f.db, "mem", "mem@ex.com", "ws-old", "MEMBER")
	seedInstanceUser(t, f.db, "man", "man@ex.com", "ws-old", "MANAGER")
	member := mintTokenFor(t, f.db, "mem", "draftlistmember000000000000")
	manager := mintTokenFor(t, f.db, "man", "draftlistmanager00000000000")
	path := func(ws string) string { return "/api/v1/workspaces/" + ws + "/pipelines/drafts" }
	const body = `{"slug":"report","document":{"slug":"report","name":"Report","definition":{"name":"report","steps":[]}}}`
	wantCode(t, f.do(f.boss, http.MethodPost, path("ws-old"), body), http.StatusOK, "save draft")

	wantCode(t, f.do(member, http.MethodGet, path("ws-old"), ""), http.StatusForbidden, "list as MEMBER")
	wantCode(t, f.do(carol, http.MethodGet, path("ws-old"), ""), http.StatusForbidden, "list as an outsider of the workspace")
	other := f.do(carol, http.MethodGet, path("ws-new"), "")
	wantCode(t, other, http.StatusOK, "list another workspace")
	if got := decodeAs[[]routineDraftListEntry](t, other.Body.Bytes()); len(got) != 0 {
		t.Fatalf("ws-new lists the drafts of ws-old: %+v", got)
	}
	w := f.do(manager, http.MethodGet, path("ws-old"), "")
	wantCode(t, w, http.StatusOK, "list")
	got := decodeAs[[]routineDraftListEntry](t, w.Body.Bytes())
	if len(got) != 1 || got[0].Slug != "report" || got[0].Revision != 1 || got[0].UpdatedAt == "" {
		t.Fatalf("drafts = %+v", got)
	}
}

// A routine's step overrides are read inside its own workspace only.
func TestListPipelineStepOverridesRoute(t *testing.T) {
	f := newInstanceFixture(t)
	carol := mintTokenFor(t, f.db, "carol", "overridescarol0000000000000")
	seedPipelineRow(t, f.db, "ws-old", "pl-report", "report")
	seedPipelineRow(t, f.db, "ws-old", "pl-other", "other")
	store := pipeline.NewStepOverrideStore(f.db)
	for _, o := range [][3]string{{"pl-report", "draft", "Be brief."}, {"pl-other", "send", "Be kind."}} {
		if err := store.Set(t.Context(), "ws-old", o[0], o[1], o[2], "model-x"); err != nil {
			t.Fatal(err)
		}
	}
	path := func(ws string) string { return "/api/v1/workspaces/" + ws + "/pipelines/report/overrides" }

	wantCode(t, f.do(carol, http.MethodGet, path("ws-old"), ""), http.StatusForbidden, "read as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodGet, path("ws-new"), ""), http.StatusNotFound, "read through another workspace")
	w := f.do(f.boss, http.MethodGet, path("ws-old"), "")
	wantCode(t, w, http.StatusOK, "read")
	type override struct {
		StepID        string `json:"step_id"`
		Prompt        string `json:"prompt"`
		ModelOverride string `json:"model_override"`
	}
	got := decodeAs[struct {
		Overrides []override `json:"overrides"`
	}](t, w.Body.Bytes()).Overrides
	if want := []override{{"draft", "Be brief.", "model-x"}}; !slices.Equal(got, want) {
		t.Fatalf("overrides = %+v, want %+v", got, want)
	}
}

// Origin bindings carry internal authority ids: only an OWNER or ADMIN of the
// routine's workspace reads them.
func TestGetPipelineOriginBindingRoute(t *testing.T) {
	f := newInstanceFixture(t)
	carol := mintTokenFor(t, f.db, "carol", "originreadcarol000000000000")
	seedInstanceUser(t, f.db, "man", "man@ex.com", "ws-old", "MANAGER")
	manager := mintTokenFor(t, f.db, "man", "originreadmanager0000000000")
	seedPipelineRow(t, f.db, "ws-old", "pl-report", "report")
	mustExec(t, f.db, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('origin-1','ws-old','root-1','chat-1','message-1','{}','2026-10-19T00:00:00Z')`)
	mustExec(t, f.db, `UPDATE pipelines SET chat_origin_id='origin-1' WHERE id='pl-report'`)
	mustExec(t, f.db, `INSERT INTO pipeline_drafts(id,workspace_id,slug,revision,document_json,updated_by,created_at,updated_at,chat_origin_id) VALUES('draft-1','ws-old','report',3,'{}','boss','2026-10-19T00:00:00Z','2026-10-19T00:00:00Z','origin-1')`)
	mustExec(t, f.db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('schedule-1','ws-old','nightly','pl-report','0 3 * * *')`)
	path := func(ws string) string { return "/api/v1/workspaces/" + ws + "/pipelines/report/origin-binding" }

	wantCode(t, f.do(manager, http.MethodGet, path("ws-old"), ""), http.StatusForbidden, "read as MANAGER")
	wantCode(t, f.do(carol, http.MethodGet, path("ws-old"), ""), http.StatusForbidden, "read as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodGet, path("ws-new"), ""), http.StatusNotFound, "read through another workspace")
	for name, token := range map[string]string{"OWNER": f.boss, "ADMIN": f.wsAdmin} {
		w := f.do(token, http.MethodGet, path("ws-old"), "")
		wantCode(t, w, http.StatusOK, "read as "+name)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("the binding may be cached: %q", w.Header().Get("Cache-Control"))
		}
		got := decodeAs[routineOriginBindingResponse](t, w.Body.Bytes())
		if got.PipelineID != "pl-report" || got.OriginID == nil || *got.OriginID != "origin-1" {
			t.Fatalf("binding = %s", w.Body)
		}
		if got.Draft == nil || got.Draft.ID != "draft-1" || got.Draft.Revision != 3 || got.Draft.OriginID == nil || *got.Draft.OriginID != "origin-1" {
			t.Fatalf("draft binding = %s", w.Body)
		}
		if len(got.Schedules) != 1 || got.Schedules[0].ID != "schedule-1" || got.Schedules[0].OriginID != nil || got.Schedules[0].PinnedVersion != nil {
			t.Fatalf("schedule bindings = %s", w.Body)
		}
	}
}

// Failed runs are grouped by the way they failed, one workspace at a time.
func TestListPipelineErrorGroupsRoute(t *testing.T) {
	f := newInstanceFixture(t)
	f.r.PipelinesHandler.SetRunStore(pipeline.NewRunStore(f.db))
	carol := mintTokenFor(t, f.db, "carol", "errorgroupscarol00000000000")
	seedPipelineRow(t, f.db, "ws-old", "pl-report", "report")
	seedPipelineRow(t, f.db, "ws-new", "pl-new", "invoices")
	for _, run := range []struct{ id, ws, pipeline, slug, status, started, step, message, fingerprint string }{
		{"run-1", "ws-old", "pl-report", "report", "failed", "2026-10-01T00:00:00Z", "fetch", "older timeout", "fp-timeout"},
		{"run-2", "ws-old", "pl-report", "report", "failed", "2026-10-02T00:00:00Z", "fetch", "newer timeout", "fp-timeout"},
		{"run-3", "ws-old", "pl-report", "report", "completed", "2026-10-03T00:00:00Z", "", "", "fp-timeout"},
		{"run-4", "ws-new", "pl-new", "invoices", "failed", "2026-10-04T00:00:00Z", "send", "refused", "fp-timeout"},
	} {
		mustExec(t, f.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,failed_at_step,error_message,error_fingerprint) VALUES(?,?,?,?,?,?,?,?,?)`,
			run.id, run.ws, run.pipeline, run.slug, run.status, run.started, run.step, run.message, run.fingerprint)
	}
	path := func(ws string) string { return "/api/v1/workspaces/" + ws + "/pipelines/runs/errors" }

	wantCode(t, f.do(carol, http.MethodGet, path("ws-old"), ""), http.StatusForbidden, "read as an outsider of the workspace")
	for _, c := range []struct {
		ws, token string
		want      pipeline.FailureGroup
	}{
		{"ws-old", f.boss, pipeline.FailureGroup{Fingerprint: "fp-timeout", Count: 2, PipelineSlug: "report", FailedAtStep: "fetch", SampleError: "newer timeout", RunIDs: []string{"run-2", "run-1"}}},
		{"ws-new", carol, pipeline.FailureGroup{Fingerprint: "fp-timeout", Count: 1, PipelineSlug: "invoices", FailedAtStep: "send", SampleError: "refused", RunIDs: []string{"run-4"}}},
	} {
		w := f.do(c.token, http.MethodGet, path(c.ws), "")
		wantCode(t, w, http.StatusOK, "read "+c.ws)
		groups := decodeAs[struct {
			Groups []pipeline.FailureGroup `json:"groups"`
		}](t, w.Body.Bytes()).Groups
		if len(groups) != 1 {
			t.Fatalf("%s: groups = %s", c.ws, w.Body)
		}
		g := groups[0]
		if g.Fingerprint != c.want.Fingerprint || g.Count != c.want.Count || g.PipelineSlug != c.want.PipelineSlug ||
			g.FailedAtStep != c.want.FailedAtStep || g.SampleError != c.want.SampleError || !slices.Equal(g.RunIDs, c.want.RunIDs) {
			t.Fatalf("%s: group = %+v, want %+v", c.ws, g, c.want)
		}
	}
}

// A run's changes are the diff of the crew that invoked it, or of the
// routine's author crew when no crew did.
func TestPipelineRunChangesRoute(t *testing.T) {
	f := newInstanceFixture(t)
	carol := mintTokenFor(t, f.db, "carol", "runchangescarol000000000000")
	asked := make(chan string, 8)
	sock := startFakeIPC(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"is_repo":true,"diff":"+hello"}`)
	}))
	r, err := NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithSocketPath(sock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	f.r = r
	seedCrewRow(t, f.db, "crew-author", "ws-old", "Author", "author")
	seedCrewRow(t, f.db, "crew-invoker", "ws-old", "Invoker", "invoker")
	seedPipelineRow(t, f.db, "ws-old", "pl-report", "report")
	mustExec(t, f.db, `UPDATE pipelines SET author_crew_id='crew-author' WHERE id='pl-report'`)
	mustExec(t, f.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,invoking_crew_id) VALUES
		('run-invoked','ws-old','pl-report','report','completed','2026-10-01T00:00:00Z','crew-invoker'),
		('run-manual','ws-old','pl-report','report','completed','2026-10-02T00:00:00Z',NULL)`)
	path := func(ws, run string) string {
		return "/api/v1/workspaces/" + ws + "/pipeline-runs/" + run + "/changes"
	}

	anonymous := f.do("", http.MethodGet, path("ws-old", "run-invoked"), "")
	wantCode(t, anonymous, http.StatusUnauthorized, "read without signing in")
	wantCode(t, f.do(carol, http.MethodGet, path("ws-old", "run-invoked"), ""), http.StatusForbidden, "read as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodGet, path("ws-new", "run-invoked"), ""), http.StatusNotFound, "read through another workspace")
	if len(asked) != 0 {
		t.Fatalf("a refused request asked for %s", <-asked)
	}
	for run, crew := range map[string]string{"run-invoked": "crew-invoker", "run-manual": "crew-author"} {
		w := f.do(f.boss, http.MethodGet, path("ws-old", run), "")
		wantCode(t, w, http.StatusOK, "read "+run)
		got := decodeAs[struct {
			IsRepo bool   `json:"is_repo"`
			Diff   string `json:"diff"`
		}](t, w.Body.Bytes())
		if !got.IsRepo || got.Diff != "+hello" {
			t.Fatalf("%s: changes = %s", run, w.Body)
		}
		if len(asked) != 1 {
			t.Fatalf("%s: asked %d times", run, len(asked))
		}
		if p := <-asked; p != "/crews/"+crew+"/git-diff" {
			t.Fatalf("%s: asked for %s, want the diff of %s", run, p, crew)
		}
	}
}
