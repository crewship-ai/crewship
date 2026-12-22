package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	now := time.Now()
	in := pipeline.SaveInput{WorkspaceID: f.ws, Slug: slug, Name: slug, LastTestRunAt: &now, LastTestRunPassed: true,
		DefinitionJSON: `{"dsl_version":"1.0","name":"` + slug + `","steps":[` + steps + `]}`,
		Author:         pipeline.AuthorMeta{CrewID: f.crew, UserID: "insider", Via: pipeline.AuthoredViaUser}}
	if run != "" {
		in.Author = pipeline.AuthorMeta{CrewID: f.crew, AgentID: "first", Via: pipeline.AuthoredViaAgent}
		in.SourceRunID, in.SourceAgentID = run, "first"
	}
	p, err := f.store.Save(t.Context(), in)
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
	p := f.save(t, "fill", "a", prompt("one"))
	f.save(t, "fill", "", prompt("one"))
	f.wantHeld(t, "saved unchanged", f.start(t, p, "", nil), false)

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
	if pinned, err = schedules.Save(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	f.wantHeld(t, "pinned to the next version", f.start(t, p, pinned.ChatOriginID, &two), false)
}
