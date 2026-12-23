package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// twoPages is a recipe fixture where run "b" answers a question about a second
// page.
type twoPages struct {
	*recipeFixture
	other string
}

func newTwoPages(t *testing.T) *twoPages {
	t.Helper()
	f := &twoPages{recipeFixture: newRecipeFixture(t)}
	f.create(t, "Other")
	if err := f.h.db.QueryRow(`SELECT id FROM pages WHERE slug='other'`).Scan(&f.other); err != nil {
		t.Fatal(err)
	}
	f.question(t, "b", f.other)
	return f
}

// wantPages checks which of the two pages work with this origin does not write.
func (f *twoPages) wantPages(t *testing.T, what, origin string, first, second bool) {
	t.Helper()
	for page, want := range map[string]bool{f.pageID: first, f.other: second} {
		if held, err := f.h.pageQuestionRoutine(t.Context(), f.ws, origin, "", page); err != nil || held != want {
			t.Errorf("%s: page %s is held %v (%v), want %v", what, page, held, err, want)
		}
	}
}

func (f *twoPages) rollback(t *testing.T, p *pipeline.Pipeline, version int) {
	t.Helper()
	if _, err := f.store.Rollback(t.Context(), p.ID, version); err != nil {
		t.Fatal(err)
	}
}

// draft saves the routine's draft with this text, by an agent in this run, by an
// agent whose run is unknown, or by a person. d is the draft it edits, or nil.
func (f *twoPages) draft(t *testing.T, slug string, d *pipeline.Draft, by, run, text string) *pipeline.Draft {
	t.Helper()
	if d == nil {
		var err error
		if d, err = f.store.GetDraft(t.Context(), f.ws, slug); err != nil {
			t.Fatal(err)
		}
	}
	document, err := json.Marshal(map[string]any{"slug": slug, "name": slug, "definition": json.RawMessage(f.saving(slug, prompt(text)).DefinitionJSON)})
	if err != nil {
		t.Fatal(err)
	}
	// What a client sends back does not name an origin.
	next := *d
	next.Document, next.UpdatedBy, next.ChatOriginID = document, by, ""
	if run != "" {
		next.SourceRunID, next.SourceAgentID = run, "first"
	}
	saved, err := f.store.SaveDraft(t.Context(), next)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// publish is a person publishing the draft as it is.
func (f *twoPages) publish(t *testing.T, d *pipeline.Draft, text string, trigger *pipeline.TriggerInput) *pipeline.Pipeline {
	t.Helper()
	in := f.saving(d.Slug, prompt(text))
	in.Publication = &pipeline.DraftPublication{ID: d.ID, Revision: d.Revision, Document: string(d.Document)}
	return f.saveWith(t, in, trigger)
}

// A routine saved again while another page is asked about is from both questions.
func TestQuestionTwoPages_Routine(t *testing.T) {
	f := newTwoPages(t)
	p := f.save(t, "fill", "a", prompt("one"))
	f.save(t, "fill", "b", prompt("two"))
	f.wantPages(t, "both", f.start(t, p, "", nil), true, true)
	f.wantPages(t, "both from another chat", f.start(t, p, f.capture(t, "x"), nil), true, true)
	one, two := 1, 2
	f.wantPages(t, "the first version", f.start(t, p, "", &one), true, false)
	f.wantPages(t, "the second version", f.start(t, p, "", &two), true, true)
	// The same content again, asked about the other page.
	f.save(t, "fill", "", prompt("three"))
	f.wantPages(t, "a person", f.start(t, p, "", nil), false, false)
	f.save(t, "fill", "b", prompt("one"))
	f.wantPages(t, "the first content from the other question", f.start(t, p, "", nil), true, true)
	f.save(t, "fill", "x", prompt("four"))
	f.wantPages(t, "an ordinary chat", f.start(t, p, "", nil), false, false)
}

func TestQuestionTwoPages_Draft(t *testing.T) {
	f := newTwoPages(t)
	d := f.draft(t, "new", nil, "agent:first", "a", "one")
	d = f.draft(t, "new", d, "agent:first", "b", "two")
	f.wantPages(t, "draft", d.ChatOriginID, true, true)
	p := f.publish(t, d, "two", nil)
	f.wantPages(t, "published", f.start(t, p, "", nil), true, true)

	// A new draft of a routine is edited from the routine.
	f.save(t, "fill", "a", prompt("one"))
	d = f.draft(t, "fill", nil, "agent:first", "b", "two")
	f.wantPages(t, "draft of a routine", d.ChatOriginID, true, true)
	d = f.draft(t, "fill", d, "insider", "", "three")
	f.wantPages(t, "draft of a person", d.ChatOriginID, false, false)
	p = f.publish(t, d, "three", nil)
	f.wantPages(t, "published by a person", f.start(t, p, "", nil), false, false)
}

// Neither a save nor a rollback to a version from another question takes a
// schedule out of its own.
func TestQuestionTwoPages_Schedule(t *testing.T) {
	f := newTwoPages(t)
	p := f.save(t, "fill", "b", prompt("one"))
	f.save(t, "fill", "", prompt("two"))
	f.save(t, "fill", "a", prompt("three"))
	s := f.schedule(t, pipeline.SaveScheduleInput{Name: "Asked", TargetPipelineID: p.ID, ChatOriginID: f.capture(t, "a"), CreatorKind: pipeline.ScheduleCreatorAgent})
	f.rollback(t, p, 1)
	f.wantPages(t, "the routine", f.start(t, p, "", nil), false, true)
	f.wantPages(t, "the schedule", f.start(t, p, f.scheduleOrigin(t, s.ID), nil), true, true)
	f.save(t, "fill", "b", prompt("four"))
	f.wantPages(t, "saved from the other question", f.start(t, p, f.scheduleOrigin(t, s.ID), nil), true, true)
	f.rollback(t, p, 2)
	f.wantPages(t, "rolled back to a person's", f.start(t, p, f.scheduleOrigin(t, s.ID), nil), false, false)
}

// The schedule and the one-time start saved with a routine follow the same rule.
func TestQuestionTwoPages_Triggers(t *testing.T) {
	f := newTwoPages(t)
	agent := func(slug, run, text string, trigger *pipeline.TriggerInput) *pipeline.Pipeline {
		in := f.saving(slug, prompt(text))
		in.Author = pipeline.AuthorMeta{CrewID: f.crew, AgentID: "first", Via: pipeline.AuthoredViaAgent}
		if in.SourceRunID = run; run != "" {
			in.SourceAgentID = "first"
		}
		return f.saveWith(t, in, trigger)
	}
	cron := pipeline.TriggerInput{Kind: pipeline.TriggerKindSchedule, CronExpr: "0 9 * * *", Timezone: "UTC", CreatorKind: pipeline.ScheduleCreatorAgent}
	once := pipeline.TriggerInput{Kind: pipeline.TriggerKindOnce, FireAt: time.Now().Add(time.Hour), CreatorKind: pipeline.ScheduleCreatorAgent}
	stored := map[string]string{
		"cron": `SELECT COALESCE(chat_origin_id,'') FROM pipeline_schedules WHERE target_pipeline_id=?`,
		"once": `SELECT COALESCE(chat_origin_id,'') FROM pending_runs WHERE pipeline_id=?`,
	}
	for slug, trigger := range map[string]pipeline.TriggerInput{"cron": cron, "once": once} {
		p := agent(slug, "a", "one", &trigger)
		f.wantPages(t, slug, f.origin(t, stored[slug], p.ID), true, false)
		agent(slug, "b", "two", &trigger)
		f.wantPages(t, slug+" from both", f.origin(t, stored[slug], p.ID), true, true)
		person := trigger
		person.CreatorKind, person.CreatorUserID = pipeline.ScheduleCreatorHuman, "insider"
		f.saveWith(t, f.saving(slug, prompt("three")), &person)
		f.wantPages(t, slug+" of a person", f.origin(t, stored[slug], p.ID), false, false)
	}
	// Saved from the question, then the routine left it without the trigger.
	p := agent("later", "a", "one", &once)
	f.save(t, "later", "", prompt("two"))
	agent("later", "", "three", &once)
	f.wantPages(t, "one-time start of an unknown agent", f.origin(t, stored["once"], p.ID), true, false)

	// A person publishes the draft an agent wrote for the other question.
	p = f.save(t, "both", "", prompt("one"))
	f.schedule(t, pipeline.SaveScheduleInput{Name: "Asked", TargetPipelineID: p.ID, ChatOriginID: f.capture(t, "a"), CreatorKind: pipeline.ScheduleCreatorAgent})
	d := f.draft(t, "both", nil, "agent:first", "b", "two")
	person := cron
	person.CreatorKind, person.CreatorUserID = pipeline.ScheduleCreatorHuman, "insider"
	f.publish(t, d, "two", &person)
	f.wantPages(t, "schedule published with a draft", f.origin(t, stored["cron"], p.ID), true, true)
}

// A schedule pinned to a version leaves the question together with it.
func TestQuestionRecipe_PinnedScheduleLeavesWithItsVersion(t *testing.T) {
	f := newTwoPages(t)
	p, one := f.save(t, "fill", "a", prompt("one")), 1
	pin := func(name, origin string) string {
		return f.schedule(t, pipeline.SaveScheduleInput{Name: name, TargetPipelineID: p.ID, TargetPipelineVersion: &one, ChatOriginID: origin, CreatorKind: pipeline.ScheduleCreatorAgent}).ID
	}
	with, another := pin("With it", ""), pin("Another", f.capture(t, "b"))
	f.save(t, "fill", "", prompt("two"))
	f.wantPages(t, "another version is saved", f.start(t, p, f.scheduleOrigin(t, with), &one), true, false)
	f.save(t, "fill", "", prompt("one"))
	f.wantPages(t, "its version is saved", f.start(t, p, f.scheduleOrigin(t, with), &one), false, false)
	f.wantPages(t, "from another question", f.start(t, p, f.scheduleOrigin(t, another), &one), false, true)
}

// An agent whose run is unknown, or has no person, brings the content of a
// question back as what it is.
func TestQuestionRecipe_UnknownAgentRepeatsTheContent(t *testing.T) {
	f := newTwoPages(t)
	f.work(t, "hook", "first", "")
	if origin := f.capture(t, "hook"); origin != "" {
		t.Fatalf("the run has origin %q", origin)
	}
	one := 1
	for slug, save := range map[string]func(text string){
		"no-run":    func(text string) { f.saveUnknown(t, "no-run", prompt(text)) },
		"no-person": func(text string) { f.save(t, "no-person", "hook", prompt(text)) },
		"draft": func(text string) {
			f.publish(t, f.draft(t, "draft", nil, "crew:"+f.crew, "", text), text, nil)
		},
	} {
		p := f.save(t, slug, "a", prompt("one"))
		f.save(t, slug, "", prompt("two"))
		s := f.schedule(t, pipeline.SaveScheduleInput{Name: slug, TargetPipelineID: p.ID, ChatOriginID: f.capture(t, "a"), CreatorKind: pipeline.ScheduleCreatorAgent}).ID
		save("three")
		f.wantPages(t, slug+" schedule", f.scheduleOrigin(t, s), true, false)
		save("one")
		f.wantPages(t, slug+" head", f.start(t, p, "", nil), true, false)
		f.wantPages(t, slug+" version", f.start(t, p, "", &one), true, false)
		f.save(t, slug, "", prompt("one"))
		f.wantPages(t, slug+" saved by a person", f.start(t, p, "", nil), false, false)
		f.wantPages(t, slug+" version saved by a person", f.start(t, p, "", &one), false, false)
	}
}

// A routine whose binding an administrator cleared takes the version's again when
// it goes back to one from a question.
func TestQuestionRecipe_RollbackAfterTheBindingWasCleared(t *testing.T) {
	f := newTwoPages(t)
	p := f.save(t, "fill", "", prompt("one"))
	f.save(t, "fill", "a", prompt("two"))
	f.save(t, "fill", "", prompt("three"))
	mustExec(t, f.h.db, `UPDATE pipelines SET chat_origin_id=NULL WHERE id=?`, p.ID)
	f.rollback(t, p, 1)
	if got := f.start(t, p, "", nil); got != "" {
		t.Errorf("a version without an origin got %q", got)
	}
	f.rollback(t, p, 2)
	f.wantPages(t, "from the question", f.start(t, p, "", nil), true, false)
}

// Only a person brings back a binding an administrator cleared: repeating the
// content from the question without one is refused and changes nothing.
func TestQuestionRecipe_UnknownAgentAfterTheBindingWasCleared(t *testing.T) {
	f := newTwoPages(t)
	f.work(t, "hook", "first", "")
	p := f.save(t, "fill", "a", prompt("one"))
	mustExec(t, f.h.db, `UPDATE pipelines SET chat_origin_id=NULL WHERE id=?`, p.ID)
	agent := f.saving("fill", prompt("one"))
	agent.Author = pipeline.AuthorMeta{CrewID: f.crew, AgentID: "first", Via: pipeline.AuthoredViaAgent}
	ran := agent
	ran.SourceRunID, ran.SourceAgentID = "hook", "first"
	d := f.draft(t, "fill", nil, "crew:"+f.crew, "", "one")
	draft := f.saving("fill", prompt("one"))
	draft.Publication = &pipeline.DraftPublication{ID: d.ID, Revision: d.Revision, Document: string(d.Document)}
	for what, in := range map[string]pipeline.SaveInput{"no run": agent, "no person": ran, "an agent's draft": draft} {
		_, err := f.store.Save(t.Context(), in)
		if !errors.Is(err, pipeline.ErrOriginBindingCleared) {
			t.Errorf("%s: %v", what, err)
		}
		w := httptest.NewRecorder()
		if !writeRoutineOriginError(w, err) || w.Code != http.StatusConflict {
			t.Errorf("%s: answered %d %s", what, w.Code, w.Body)
		}
		if got := f.origin(t, `SELECT COALESCE(chat_origin_id,'') FROM pipelines WHERE id=?`, p.ID); got != "" {
			t.Errorf("%s: the routine is bound to %q again", what, got)
		}
	}
	// Other content, and a person, save as before.
	f.saveUnknown(t, "fill", prompt("two"))
	f.save(t, "fill", "", prompt("one"))
	if got := f.start(t, p, "", nil); got != "" {
		t.Errorf("saved by a person: the run has origin %q", got)
	}
}

// Nor does a schedule for the version from the question, new or changed. One a
// person makes runs it.
func TestQuestionRecipe_ScheduleAfterTheBindingWasCleared(t *testing.T) {
	f := newTwoPages(t)
	one, two := 1, 2
	p := f.save(t, "fill", "a", prompt("one"))
	f.save(t, "fill", "", prompt("two"))
	bound := f.schedule(t, pipeline.SaveScheduleInput{Name: "bound", TargetPipelineID: p.ID, TargetPipelineVersion: &one, CreatorKind: pipeline.ScheduleCreatorAgent})
	mustExec(t, f.h.db, `UPDATE pipelines SET chat_origin_id=NULL WHERE id=?`, p.ID)
	mustExec(t, f.h.db, `UPDATE pipeline_versions SET chat_origin_id=NULL WHERE pipeline_id=? AND version=2`, p.ID)
	store := pipeline.NewScheduleStore(f.h.db)
	input := func(id string, version *int, kind, user string) pipeline.SaveScheduleInput {
		return pipeline.SaveScheduleInput{ID: id, WorkspaceID: f.ws, Name: "S", TargetPipelineID: p.ID, TargetPipelineVersion: version, CronExpr: "0 9 * * *", Timezone: "UTC", CreatorKind: kind, CreatorUserID: user}
	}
	agent, human := pipeline.ScheduleCreatorAgent, pipeline.ScheduleCreatorHuman
	free, pinned := f.schedule(t, input("", nil, agent, "")), f.schedule(t, input("", &two, agent, ""))
	for what, id := range map[string]string{"new": "", "unpinned": free.ID, "other version": pinned.ID} {
		_, err := store.SaveValidated(t.Context(), input(id, &one, agent, ""))
		if !errors.Is(err, pipeline.ErrOriginBindingCleared) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM pipeline_schedules WHERE target_pipeline_version=1`); n != 1 {
		t.Errorf("%d schedules run the version, want only the one from before", n)
	}
	// The one from before, and one a person makes or changes, stay possible.
	for what, in := range map[string]pipeline.SaveScheduleInput{"from before": input(bound.ID, &one, agent, ""), "a person's": input("", &one, human, "insider"), "changed by a person": input(free.ID, &one, human, "insider")} {
		if _, err := store.SaveValidated(t.Context(), in); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}
