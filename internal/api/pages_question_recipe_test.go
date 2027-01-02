package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// recipeFixture runs real routines whose agent steps only record the origin the
// executor hands them.
type recipeFixture struct {
	*handOnFixture
	store *pipeline.Store
	exec  *pipeline.Executor
	waits *pipeline.SQLWaitpointStore
	steps chan string
}

func (f *recipeFixture) RunStep(_ context.Context, req pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	f.steps <- req.ChatOriginID
	return pipeline.AgentStepResult{Output: "done"}, nil
}

func newRecipeFixture(t *testing.T) *recipeFixture {
	t.Helper()
	f := &recipeFixture{handOnFixture: newHandOnFixture(t), steps: make(chan string, 8)}
	db := f.h.db
	f.store, f.waits = pipeline.NewStore(db), pipeline.NewSQLWaitpointStore(db)
	t.Cleanup(f.waits.Close)
	f.exec = pipeline.NewExecutor(f.store, pipeline.NewResolver(db), f, nil).WithRunStore(pipeline.NewRunStore(db)).
		WithExecutionStore(pipeline.NewExecutionStore(db)).WithWaitpointStore(f.waits).WithRunRegistry(pipeline.NewRunRegistry())
	f.question(t, "a", f.pageID)
	f.question(t, "x", "")
	return f
}

// capture is the origin of work this run hands on.
func (f *handOnFixture) capture(t *testing.T, run string) string {
	t.Helper()
	tx, err := f.h.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	o, err := runauthority.CaptureOrigin(t.Context(), tx, run, "first", f.ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return o.ID
}

const recipeAgentStep = `{"id":"write","type":"agent_run","agent_slug":"first","prompt":"PROMPT"}`

// save saves the routine from this agent run, or by a person when run is empty.
func (f *recipeFixture) save(t *testing.T, slug, run, steps string) *pipeline.Pipeline {
	t.Helper()
	in := f.saving(slug, steps)
	if run != "" {
		in.Author = pipeline.AuthorMeta{CrewID: f.crew, AgentID: "first", Via: pipeline.AuthoredViaAgent}
		in.SourceRunID, in.SourceAgentID = run, "first"
	}
	return f.saveWith(t, in, nil)
}

// saveUnknown saves the routine by an agent whose run is not known.
func (f *recipeFixture) saveUnknown(t *testing.T, slug, steps string) *pipeline.Pipeline {
	t.Helper()
	in := f.saving(slug, steps)
	in.Author = pipeline.AuthorMeta{CrewID: f.crew, AgentID: "first", Via: pipeline.AuthoredViaAgent}
	return f.saveWith(t, in, nil)
}

func (f *recipeFixture) saving(slug, steps string) pipeline.SaveInput {
	now := time.Now()
	return pipeline.SaveInput{WorkspaceID: f.ws, Slug: slug, Name: slug, LastTestRunAt: &now, LastTestRunPassed: true,
		DefinitionJSON: `{"dsl_version":"1.0","name":"` + slug + `","steps":[` + steps + `]}`,
		Author:         pipeline.AuthorMeta{CrewID: f.crew, UserID: "insider", Via: pipeline.AuthoredViaUser}}
}

func (f *recipeFixture) saveWith(t *testing.T, in pipeline.SaveInput, trigger *pipeline.TriggerInput) *pipeline.Pipeline {
	t.Helper()
	p, _, err := f.store.SaveWithTrigger(t.Context(), in, trigger)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// start runs the routine and returns the origin its agent step got.
func (f *recipeFixture) start(t *testing.T, p *pipeline.Pipeline, origin string, pin *int) string {
	t.Helper()
	res, err := f.exec.Run(t.Context(), pipeline.RunInput{PipelineID: p.ID, WorkspaceID: f.ws, Mode: pipeline.ModeRun, ChatOriginID: origin, PinnedVersion: pin})
	if err != nil || res.Status != "COMPLETED" {
		t.Fatalf("run: %+v %v", res, err)
	}
	return <-f.steps
}

// deferred runs the version through the queue of deferred starts and returns the
// origin its agent step got.
func (f *recipeFixture) deferred(t *testing.T, p *pipeline.Pipeline, id string, pin *int) string {
	t.Helper()
	pending := pipeline.NewPendingRunStore(f.h.db)
	if _, _, err := pending.Enqueue(t.Context(), pipeline.PendingRun{ID: "pending-" + id, WorkspaceID: f.ws, PipelineID: p.ID, PipelineSlug: p.Slug, FireAt: time.Now().Add(-time.Second), PinnedVersion: pin}); err != nil {
		t.Fatal(err)
	}
	dispatcher := pipeline.NewPendingRunDispatcher(pending, f.exec, newTestLogger())
	dispatcher.Start(t.Context())
	defer dispatcher.Stop()
	select {
	case origin := <-f.steps:
		return origin
	case <-time.After(10 * time.Second):
		t.Fatal("the deferred run did not start")
		return ""
	}
}

// wantHeld checks what the host asks for a routine's own page step, and what an
// agent the routine starts may do.
func (f *recipeFixture) wantHeld(t *testing.T, what, origin string, want bool) {
	t.Helper()
	if held, err := f.h.pageQuestionRoutine(t.Context(), f.ws, origin, "", f.pageID); err != nil || held != want {
		t.Errorf("%s: the routine is held %v (%v), want %v", what, held, err, want)
	}
	run := "step-" + strings.ReplaceAll(what, " ", "-")
	f.work(t, run, f.agent, origin)
	push, read := f.pushTo(t, "health", f.agent), f.call("read", "health", 0)
	for name, w := range map[string]*httptest.ResponseRecorder{"push": push, "read": read} {
		if held := strings.Contains(w.Body.String(), "question_read_only"); held != want {
			t.Errorf("%s: %s of its agent is held %v, want %v: %s", what, name, held, want, w.Body)
		}
	}
	f.end(t, run)
}

func prompt(text string) string { return strings.Replace(recipeAgentStep, "PROMPT", text, 1) }

// A version saved while a question about the page was answered does not write the
// page, whoever or whatever starts it. A version saved afterwards does.
func TestQuestionRecipe_VersionSavedFromAQuestion(t *testing.T) {
	f := newRecipeFixture(t)
	first := f.save(t, "fill", "", prompt("one"))
	asked := f.save(t, "fill", "a", prompt("two"))
	f.as("first").end(t, "a")
	other := f.capture(t, "x")
	f.as("first").end(t, "x")
	pinned := 2

	f.wantHeld(t, "no origin of its own", f.start(t, asked, "", nil), true)
	got := f.start(t, asked, other, nil)
	f.wantHeld(t, "another chat", got, true)
	if again := f.start(t, asked, other, nil); again != got {
		t.Errorf("the second start made another origin: %s, %s", again, got)
	}
	was, err := runauthority.ValidateOriginReceipt(t.Context(), f.h.db, other, f.ws)
	if err != nil {
		t.Fatal(err)
	}
	is, err := runauthority.ValidateOriginReceipt(t.Context(), f.h.db, got, f.ws)
	if err != nil || *is.HumanAuthority != *was.HumanAuthority || is.ChatID != was.ChatID {
		t.Fatalf("the run has other rights: %+v %v, want %+v", is, err, was)
	}
	// Another page is not what the question was about.
	f.create(t, "Other")
	var page string
	if err := f.h.db.QueryRow(`SELECT id FROM pages WHERE slug='other'`).Scan(&page); err != nil {
		t.Fatal(err)
	}
	if held, err := f.h.pageQuestionRoutine(t.Context(), f.ws, got, "", page); err != nil || held {
		t.Errorf("another page is held: %v %v", held, err)
	}

	// A person saves the routine again: the new version is theirs, the old one
	// is still from the question.
	head := f.save(t, "fill", "", prompt("three"))
	f.wantHeld(t, "saved by a person", f.start(t, head, "", nil), false)
	f.wantHeld(t, "saved by a person from another chat", f.start(t, head, other, nil), false)
	f.wantHeld(t, "pinned", f.start(t, head, "", &pinned), true)
	f.wantHeld(t, "pinned from another chat", f.start(t, head, other, &pinned), true)

	// Going back to a version brings back what it was saved from.
	if _, err := f.store.Rollback(t.Context(), first.ID, 2); err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "rolled back to it", f.start(t, head, "", nil), true)
	if _, err := f.store.Rollback(t.Context(), first.ID, 1); err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "rolled back before it", f.start(t, head, "", nil), false)
}

func TestQuestionRecipe_SavedAgainFromAnOrdinaryChat(t *testing.T) {
	f := newRecipeFixture(t)
	f.save(t, "fill", "a", prompt("one"))
	p := f.save(t, "fill", "x", prompt("two"))
	f.wantHeld(t, "ordinary chat", f.start(t, p, "", nil), false)
}

// A person's save of the unpublished draft, or of the version itself unchanged,
// ends it too. Publishing a draft as the agent left it does not.
func TestQuestionRecipe_DraftsAndUnchangedText(t *testing.T) {
	f := newRecipeFixture(t)
	p, one := f.save(t, "fill", "a", prompt("one")), 1
	f.wantHeld(t, "deferred before", f.deferred(t, p, "before", &one), true)
	f.save(t, "fill", "", prompt("one"))
	f.wantHeld(t, "saved unchanged", f.start(t, p, "", nil), false)
	f.wantHeld(t, "saved unchanged and pinned", f.start(t, p, "", &one), false)
	f.wantHeld(t, "saved unchanged and deferred", f.deferred(t, p, "after", &one), false)
	// The question does not come back to a version somebody saved.
	f.save(t, "fill", "a", prompt("one"))
	f.wantHeld(t, "asked again, pinned", f.start(t, p, "", &one), false)
	// An agent's save that names no run says nothing about its origin.
	f.save(t, "quiet", "a", prompt("quiet"))
	now := time.Now()
	quiet, err := f.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: f.ws, Slug: "quiet", Name: "quiet", LastTestRunAt: &now, LastTestRunPassed: true,
		DefinitionJSON: `{"dsl_version":"1.0","name":"quiet","steps":[` + prompt("quiet") + `]}`, Author: pipeline.AuthorMeta{CrewID: f.crew, AgentID: "first", Via: pipeline.AuthoredViaAgent}})
	if err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "agent without a run", f.start(t, quiet, "", nil), true)
	f.wantHeld(t, "agent without a run, pinned", f.start(t, quiet, "", &one), true)

	document := func(text string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"slug": "draft", "name": "Draft", "definition": json.RawMessage(`{"dsl_version":"1.0","name":"draft","steps":[` + prompt(text) + `]}`)})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	publish := func(d *pipeline.Draft, text string) *pipeline.Pipeline {
		now := time.Now()
		published, err := f.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: f.ws, Slug: "draft", Name: "Draft", LastTestRunAt: &now, LastTestRunPassed: true,
			DefinitionJSON: `{"dsl_version":"1.0","name":"draft","steps":[` + prompt(text) + `]}`,
			Author:         pipeline.AuthorMeta{CrewID: f.crew, UserID: "insider", Via: pipeline.AuthoredViaUser},
			Publication:    &pipeline.DraftPublication{ID: d.ID, Revision: d.Revision, Document: string(d.Document)}})
		if err != nil {
			t.Fatal(err)
		}
		return published
	}
	d, err := f.store.SaveDraft(t.Context(), pipeline.Draft{WorkspaceID: f.ws, Slug: "draft", Document: document("agent"), UpdatedBy: "agent:first", SourceRunID: "a", SourceAgentID: "first"})
	if err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "published as the agent left it", f.start(t, publish(d, "agent"), "", nil), true)
	if d, err = f.store.GetDraft(t.Context(), f.ws, "draft"); err != nil {
		t.Fatal(err)
	}
	d.Document, d.UpdatedBy = document("person"), "insider"
	if d, err = f.store.SaveDraft(t.Context(), *d); err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "draft saved by a person", f.start(t, publish(d, "person"), "", nil), false)
}

// The question reaches a routine called from another one, and everything the
// calling routine starts.
func TestQuestionRecipe_NestedRoutines(t *testing.T) {
	f := newRecipeFixture(t)
	other := f.capture(t, "x")
	call := func(slug string) string { return `{"id":"c","type":"call_pipeline","pipeline_slug":"` + slug + `"}` }
	f.save(t, "inner-asked", "a", prompt("inner"))
	f.save(t, "inner-plain", "", prompt("inner"))
	outer := f.save(t, "outer-plain", "", call("inner-asked"))
	asked := f.save(t, "outer-asked", "a", call("inner-plain"))
	plain := f.save(t, "outer-both", "", call("inner-plain"))
	for _, origin := range []string{"", other} {
		f.wantHeld(t, "called"+origin, f.start(t, outer, origin, nil), true)
		f.wantHeld(t, "caller"+origin, f.start(t, asked, origin, nil), true)
		f.wantHeld(t, "neither"+origin, f.start(t, plain, origin, nil), false)
	}
}

// A run that waited keeps what it started with, also when the routine was saved
// again meanwhile.
func TestQuestionRecipe_ResumedRun(t *testing.T) {
	for _, asked := range []bool{true, false} {
		f := newRecipeFixture(t)
		other := f.capture(t, "x")
		gate := `{"id":"gate","type":"wait","wait":{"kind":"approval","approval_prompt":"go?"}},`
		from, then := "a", ""
		if !asked {
			from, then = "", "a"
		}
		p := f.save(t, "fill", from, gate+prompt("one"))
		res, err := f.exec.Run(t.Context(), pipeline.RunInput{PipelineID: p.ID, WorkspaceID: f.ws, Mode: pipeline.ModeRun, ChatOriginID: other})
		if err != nil || res.Status != "WAITING" {
			t.Fatalf("start: %+v %v", res, err)
		}
		f.save(t, "fill", then, gate+prompt("two"))
		if err := f.waits.CompleteApproval(t.Context(), f.ws, res.WaitpointToken, true, "insider", ""); err != nil {
			t.Fatal(err)
		}
		f.exec.ResumeAfterApproval(res.RunID, newTestLogger())
		select {
		case origin := <-f.steps:
			f.wantHeld(t, "resumed", origin, asked)
		case <-time.After(10 * time.Second):
			t.Fatal("the run did not resume")
		}
	}
}

// Work handed on from an agent step for the person who started the routine is
// theirs, and still from the question.
func TestQuestionRecipe_HandedOnForTheStarter(t *testing.T) {
	f := newRecipeFixture(t)
	p := f.save(t, "fill", "a", prompt("one"))
	origin := f.start(t, p, "", nil)
	f.as("first").journal(t, "s1", "run.started", map[string]any{"trigger_type": "ROUTINE", "host_admitted": true, "chat_id": "step-s1", "chat_origin_id": origin,
		"metadata": map[string]any{"pipeline_run_id": "routine-s1", "step_id": "s1", runauthority.StarterKey: "editor"}})
	next := f.capture(t, "s1")
	o, err := runauthority.ValidateOriginReceipt(t.Context(), f.h.db, next, f.ws)
	if err != nil || o.HumanAuthority.UserID != "editor" {
		t.Fatalf("handed on for %+v, %v", o.HumanAuthority, err)
	}
	f.wantHeld(t, "handed on", next, true)
}

// A schedule saved with the routine follows it. One pinned to the version from
// the question is free once it is pinned to another.
func TestQuestionRecipe_Schedules(t *testing.T) {
	f := newRecipeFixture(t)
	p := f.save(t, "fill", "a", prompt("one"))
	schedules := pipeline.NewScheduleStore(f.h.db)
	in := pipeline.SaveScheduleInput{WorkspaceID: f.ws, Name: "Pinned", TargetPipelineID: p.ID, CronExpr: "0 9 * * *", Timezone: "UTC"}
	one, two := 1, 2
	in.TargetPipelineVersion = &one
	pinned, err := schedules.Save(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	in.Name, in.TargetPipelineVersion, in.ChatOriginID = "With it", nil, f.origin(t, `SELECT chat_origin_id FROM pipelines WHERE slug='fill'`)
	unpinned, err := schedules.Save(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "schedule before", f.start(t, p, unpinned.ChatOriginID, nil), true)
	p = f.save(t, "fill", "", prompt("two"))
	f.wantHeld(t, "schedule after", f.start(t, p, f.origin(t, `SELECT chat_origin_id FROM pipeline_schedules WHERE id=?`, unpinned.ID), nil), false)
	f.wantHeld(t, "pinned schedule", f.start(t, p, f.origin(t, `SELECT chat_origin_id FROM pipeline_schedules WHERE id=?`, pinned.ID), &one), true)
	in.ID, in.Name, in.TargetPipelineVersion, in.ChatOriginID = pinned.ID, "Pinned", &two, ""
	in.CreatorKind, in.CreatorUserID = pipeline.ScheduleCreatorHuman, "insider"
	if pinned, err = schedules.Save(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "pinned to the next version", f.start(t, p, pinned.ChatOriginID, &two), false)
}

func (f *recipeFixture) scheduleOrigin(t *testing.T, id string) string {
	t.Helper()
	return f.origin(t, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_schedules WHERE id=?`, id)
}

func (f *recipeFixture) schedule(t *testing.T, in pipeline.SaveScheduleInput) *pipeline.Schedule {
	t.Helper()
	in.WorkspaceID, in.Timezone = f.ws, "UTC"
	if in.CronExpr == "" {
		in.CronExpr = "0 9 * * *"
	}
	saved, err := pipeline.NewScheduleStore(f.h.db).SaveValidated(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// The schedule saved with a version from a question is free as soon as the
// routine leaves the question, by a rollback or by a save, however many times it
// was asked about in between.
func TestQuestionRecipe_ScheduleAfterRollback(t *testing.T) {
	f := newRecipeFixture(t)
	first := f.save(t, "fill", "", prompt("one"))
	f.save(t, "fill", "a", prompt("two"))
	s := f.schedule(t, pipeline.SaveScheduleInput{Name: "With it", TargetPipelineID: first.ID, ChatOriginID: f.capture(t, "a"), CreatorKind: pipeline.ScheduleCreatorAgent})
	f.wantHeld(t, "before", f.start(t, first, f.scheduleOrigin(t, s.ID), nil), true)
	rollback := func(version int) *pipeline.Pipeline {
		p, err := f.store.Rollback(t.Context(), first.ID, version)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	f.wantHeld(t, "rolled back", f.start(t, rollback(1), f.scheduleOrigin(t, s.ID), nil), false)
	f.wantHeld(t, "forward again", f.start(t, rollback(2), f.scheduleOrigin(t, s.ID), nil), true)
	rollback(1)
	p := f.save(t, "fill", "", prompt("three"))
	f.wantHeld(t, "saved after a rollback", f.start(t, p, f.scheduleOrigin(t, s.ID), nil), false)

	f.question(t, "a2", f.pageID)
	p = f.save(t, "twice", "a", prompt("one"))
	s = f.schedule(t, pipeline.SaveScheduleInput{Name: "Twice", TargetPipelineID: p.ID, ChatOriginID: f.capture(t, "a"), CreatorKind: pipeline.ScheduleCreatorAgent})
	p = f.save(t, "twice", "a2", prompt("two"))
	f.wantHeld(t, "asked twice", f.start(t, p, f.scheduleOrigin(t, s.ID), nil), true)
	p = f.save(t, "twice", "", prompt("three"))
	f.wantHeld(t, "asked twice then saved", f.start(t, p, f.scheduleOrigin(t, s.ID), nil), false)
}

// A schedule made from a question for a routine that is not from it is free once
// a person sets what it runs. Turning it off and on, or an agent's edit, is not
// that.
func TestQuestionRecipe_ScheduleOfAnotherRoutine(t *testing.T) {
	f := newRecipeFixture(t)
	p := f.save(t, "plain", "", prompt("one"))
	asked, other := f.capture(t, "a"), f.capture(t, "x")
	in := pipeline.SaveScheduleInput{Name: "Asked", TargetPipelineID: p.ID, ChatOriginID: asked, CreatorKind: pipeline.ScheduleCreatorAgent, Enabled: true}
	s := f.schedule(t, in)
	in.ID = s.ID
	edit := func(what string, want bool, change func(*pipeline.SaveScheduleInput)) {
		t.Helper()
		next := in
		next.ChatOriginID = ""
		change(&next)
		f.schedule(t, next)
		f.wantHeld(t, what, f.start(t, p, f.scheduleOrigin(t, s.ID), nil), want)
	}
	person := func(next *pipeline.SaveScheduleInput) {
		next.CreatorKind, next.CreatorUserID = pipeline.ScheduleCreatorHuman, "insider"
	}
	edit("off", true, func(n *pipeline.SaveScheduleInput) { person(n); n.KeepCreator, n.Enabled = true, false })
	edit("on", true, func(n *pipeline.SaveScheduleInput) { person(n); n.KeepCreator = true })
	edit("agent", true, func(n *pipeline.SaveScheduleInput) { n.CronExpr = "0 10 * * *" })
	edit("agent from another chat", true, func(n *pipeline.SaveScheduleInput) { n.CronExpr, n.ChatOriginID = "0 11 * * *", other })
	f.save(t, "plain", "", prompt("two"))
	f.wantHeld(t, "the routine is saved", f.start(t, p, f.scheduleOrigin(t, s.ID), nil), true)
	edit("person", false, func(n *pipeline.SaveScheduleInput) { person(n); n.CronExpr = "0 12 * * *" })
}

// Without an origin nothing is written anywhere: no copy, no binding.
func TestQuestionRecipe_WithoutAnOriginNothingChanges(t *testing.T) {
	f := newRecipeFixture(t)
	p := f.save(t, "plain", "", prompt("one"))
	f.save(t, "plain", "", prompt("two"))
	f.save(t, "plain", "", prompt("one"))
	in := pipeline.SaveScheduleInput{Name: "Plain", TargetPipelineID: p.ID, CreatorKind: pipeline.ScheduleCreatorHuman, CreatorUserID: "insider"}
	s := f.schedule(t, in)
	in.ID, in.CronExpr = s.ID, "0 10 * * *"
	f.schedule(t, in)
	if _, err := f.store.Rollback(t.Context(), p.ID, 2); err != nil {
		t.Fatal(err)
	}
	if origin := f.start(t, p, "", nil); origin != "" {
		t.Errorf("the run got origin %q", origin)
	}
	if n := pageAuthorityCount(t, f.h.db, `SELECT (SELECT COUNT(*) FROM execution_origins)+(SELECT COUNT(*) FROM pipelines WHERE chat_origin_id IS NOT NULL)
		+(SELECT COUNT(*) FROM pipeline_versions WHERE chat_origin_id IS NOT NULL)+(SELECT COUNT(*) FROM pipeline_schedules WHERE chat_origin_id IS NOT NULL)`); n != 0 {
		t.Errorf("%d origins or bindings, want none", n)
	}
}

// Publishing a draft that a person took out of the question takes the routine
// out of it too: the published version and the routine have the draft's origin.
func TestQuestionRecipe_PublishedSharedDraft(t *testing.T) {
	f := newRecipeFixture(t)
	p := f.save(t, "shared", "a", prompt("one"))
	bound := f.origin(t, `SELECT chat_origin_id FROM pipelines WHERE id=?`, p.ID)
	var revision int
	if err := f.h.db.QueryRow(`SELECT publication_revision FROM pipelines WHERE id=?`, p.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	definition := `{"dsl_version":"1.0","name":"shared","steps":[` + prompt("two") + `]}`
	draft, err := f.store.SaveDraft(t.Context(), pipeline.Draft{WorkspaceID: f.ws, Slug: "shared", BasePipelineID: p.ID, BaseRevision: revision, ChatOriginID: bound, UpdatedBy: "insider",
		Document: json.RawMessage(`{"slug":"shared","name":"Shared","definition":` + definition + `}`)})
	if err != nil {
		t.Fatal(err)
	}
	if draft.ChatOriginID == bound {
		t.Fatal("the draft did not leave the question")
	}
	tx, err := f.h.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := f.store.AdoptDraftOriginIn(t.Context(), tx, *draft); err != nil {
		t.Fatal(err)
	}
	var origin string
	if err := tx.QueryRow(`SELECT chat_origin_id FROM pipelines WHERE id=?`, p.ID).Scan(&origin); err != nil || origin != draft.ChatOriginID {
		t.Fatalf("the routine has origin %q, %v; want the draft's %q", origin, err, draft.ChatOriginID)
	}
	grant := access.PublicationGrantBinding{WorkspaceID: f.ws, PublisherID: "insider", PublisherMembershipID: "member", Right: access.Right{Kind: "agent", ID: "first", Operation: "run"}, GrantID: "grant", IssuerID: "issuer", IssuerMembershipID: "issuer-member"}
	canonical, fingerprint, err := access.CanonicalPublicationAuthority(access.PublicationAuthority{Schema: access.PublicationAuthoritySchema, WorkspaceID: f.ws, PipelineID: p.ID, PublisherID: "insider", PublisherMembershipID: "member",
		RootCrewID: f.crew, ActingAgentID: "first", RootOriginID: origin, Execution: []access.PublicationGrantBinding{grant},
		Agents: []access.PublicationAgentBinding{{StepID: "write", AgentID: "first", CrewID: f.crew, Profile: "responses_text", PolicyHash: strings.Repeat("c", 64), CredentialID: "credential", GrantID: "provider-grant", CredentialRevision: strings.Repeat("d", 64), Model: "gpt-test", MaxOutputTokens: 4096}}})
	if err != nil {
		t.Fatal(err)
	}
	version, err := f.store.PublishDraftIn(t.Context(), tx, "insider", *draft, canonical, fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for what, got := range map[string]string{
		"the routine": f.origin(t, `SELECT chat_origin_id FROM pipelines WHERE id=?`, p.ID),
		"the version": f.origin(t, `SELECT chat_origin_id FROM pipeline_versions WHERE pipeline_id=? AND version=?`, p.ID, version),
	} {
		if got != draft.ChatOriginID {
			t.Errorf("%s has origin %q, want the draft's %q", what, got, draft.ChatOriginID)
		}
		f.wantHeld(t, "published "+what, got, false)
	}
}
