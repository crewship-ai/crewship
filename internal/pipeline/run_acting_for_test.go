package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// actingForRig runs real routines and reads what their page step tells the host.
type actingForRig struct {
	t       *testing.T
	db      *sql.DB
	store   *Store
	exec    *Executor
	actions *recordingCrewship
}

func newActingForRig(t *testing.T) *actingForRig {
	t.Helper()
	r := &actingForRig{t: t, db: testutil.MigratedSQLDB(t), actions: &recordingCrewship{}}
	r.sql(`INSERT INTO workspaces (id, name, slug) VALUES ('ws_test', 'W', 'w')`)
	r.sql(`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew_a', 'ws_test', 'A', 'a')`)
	r.sql(`INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('agent_lead', 'ws_test', 'crew_a', 'Lead', 'lead')`)
	for _, u := range []string{"mia", "bob"} {
		r.sql(`INSERT INTO users (id, email) VALUES (?, ?)`, u, u+"@example.test")
		r.sql(`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, 'ws_test', ?, 'MANAGER')`, "m-"+u, u)
	}
	r.store = NewStore(r.db)
	r.exec = NewExecutor(r.store, NewResolver(r.db), newMockRunner(), nil).WithCrewshipActions(r.actions).WithRunStore(NewRunStore(r.db))
	return r
}

func (r *actingForRig) sql(q string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(q, args...); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
}

// origin is a chat the person asked from; the same person may have several.
func (r *actingForRig) origin(id, user string) string {
	r.t.Helper()
	r.sql(`INSERT INTO chats (id, workspace_id, agent_id, created_by, visibility) VALUES (?, 'ws_test', 'agent_lead', ?, 'group')`, "chat-"+id, user)
	receipt, err := chataudience.CaptureTrusted(r.t.Context(), r.db, "chat-"+id, user, nil)
	if err != nil || receipt == nil {
		r.t.Fatalf("receipt: %+v, %v", receipt, err)
	}
	raw, _ := json.Marshal(receipt)
	r.sql(`INSERT INTO execution_origins (id, workspace_id, root_run_id, chat_id, trigger_message_id, human_authority, created_at)
		VALUES (?, 'ws_test', ?, ?, 'msg', ?, '2026-12-22T00:00:00Z')`, id, "root-"+id, "chat-"+id, string(raw))
	return id
}

const (
	pageStepDSL = `{"dsl_version":"1.0","name":"p","steps":[{"id":"s","type":"crewship","action":"page.create","args":{"name":"%NAME%","panels":[]}}]}`
	callStepDSL = `{"dsl_version":"1.0","name":"p","steps":[{"id":"s","type":"call_pipeline","pipeline_slug":"%NAME%"}]}`
)

// save stores a version of a routine; origin "" is a save no chat is known for.
func (r *actingForRig) save(slug, dsl string, via AuthoredVia, origin string) *Pipeline {
	r.t.Helper()
	in := validSaveInput(slug)
	in.DefinitionJSON = dsl
	in.Author.Via, in.ChatOriginID = via, origin
	if via != AuthoredViaAgent {
		in.Author.UserID, in.Author.AgentID = "mia", ""
	}
	p, err := r.store.Save(context.Background(), in)
	if err != nil {
		r.t.Fatalf("save %s: %v", slug, err)
	}
	return p
}

func named(dsl, name string) string { return strings.Replace(dsl, "%NAME%", name, 1) }

// schedule stores a schedule and returns the run of an occurrence due now.
func (r *actingForRig) schedule(p *Pipeline, pin *int, kind, origin string) RunInput {
	r.t.Helper()
	r.sql(`INSERT INTO pipeline_schedules (id, workspace_id, name, target_pipeline_id, cron_expr, creator_kind, creator_user_id, creator_set_at, chat_origin_id)
		VALUES ('sch', 'ws_test', 'S', ?, '* * * * *', NULLIF(?, ''), CASE ? WHEN 'human' THEN 'mia' END, '2026-12-22T10:00:00Z', NULLIF(?, ''))`, p.ID, kind, kind, origin)
	due := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)
	return RunInput{PipelineID: p.ID, PinnedVersion: pin, ChatOriginID: origin, TriggeredVia: TriggeredViaSchedule, TriggeredByID: "sch", DueAt: &due}
}

func (r *actingForRig) want(in RunInput, origin, actingFor string) {
	r.t.Helper()
	in.WorkspaceID, in.Mode = "ws_test", ModeRun
	r.actions.seen = nil
	res, err := r.exec.Run(context.Background(), in)
	if err != nil || res.Status != "COMPLETED" || len(r.actions.seen) != 1 {
		r.t.Fatalf("run: %+v, %v; page steps: %d", res, err, len(r.actions.seen))
	}
	if got := r.actions.seen[0]; got.ActingFor != actingFor || got.ChatOriginID != origin {
		r.t.Fatalf("acting for %q with origin %q, want %q with %q", got.ActingFor, got.ChatOriginID, actingFor, origin)
	}
}

// Who wrote what runs is a property of the version that runs.
func TestActingFor_SelectedVersion(t *testing.T) {
	one, two := 1, 2
	setup := func(t *testing.T, first, second AuthoredVia) (*actingForRig, *Pipeline) {
		r := newActingForRig(t)
		r.save("page", named(pageStepDSL, "First"), first, "")
		return r, r.save("page", named(pageStepDSL, "Second"), second, "")
	}
	t.Run("pinned to an agent's version, a person's is current", func(t *testing.T) {
		r, p := setup(t, AuthoredViaAgent, AuthoredViaUser)
		r.want(r.schedule(p, &one, ScheduleCreatorHuman, ""), "", ActingForUnknown)
	})
	t.Run("pinned webhook", func(t *testing.T) {
		r, p := setup(t, AuthoredViaAgent, AuthoredViaUser)
		r.want(RunInput{PipelineID: p.ID, PinnedVersion: &one, TriggeredVia: TriggeredViaWebhook, TriggeredByID: "wh"}, "", ActingForUnknown)
		r.want(RunInput{PipelineID: p.ID, PinnedVersion: &two, TriggeredVia: TriggeredViaWebhook, TriggeredByID: "wh"}, "", ActingForUnattended)
	})
	t.Run("pinned to a person's version, an agent's is current", func(t *testing.T) {
		r, p := setup(t, AuthoredViaUser, AuthoredViaAgent)
		in := r.schedule(p, &one, ScheduleCreatorHuman, "")
		r.want(in, "", ActingForUnattended)
		in.PinnedVersion = nil
		r.want(in, "", ActingForUnknown)
	})
	t.Run("unknown kind of author", func(t *testing.T) {
		r, p := setup(t, AuthoredViaUser, AuthoredViaUser)
		in := r.schedule(p, nil, ScheduleCreatorHuman, "")
		r.want(in, "", ActingForUnattended)
		r.sql(`UPDATE pipeline_versions SET author_type = 'system' WHERE version = 2`)
		r.want(in, "", ActingForUnknown)
	})
	t.Run("called routine", func(t *testing.T) {
		r, _ := setup(t, AuthoredViaUser, AuthoredViaAgent)
		caller := r.save("caller", named(callStepDSL, "page"), AuthoredViaUser, "")
		in := r.schedule(caller, nil, ScheduleCreatorHuman, "")
		r.want(in, "", ActingForUnknown)
		r.sql(`UPDATE pipelines SET authored_via = 'agent_tool_call'`) // only the version counts
		r.save("page", named(pageStepDSL, "Third"), AuthoredViaUser, "")
		r.want(in, "", ActingForUnattended)
	})
	t.Run("resumed after the routine changed", func(t *testing.T) {
		r, p := setup(t, AuthoredViaAgent, AuthoredViaUser)
		in := r.schedule(p, nil, ScheduleCreatorHuman, "")
		first, err := r.store.GetVersion(context.Background(), p.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := NewRunStore(r.db).Insert(context.Background(), &RunRecord{ID: "run_r", WorkspaceID: "ws_test", PipelineID: p.ID, PipelineSlug: "page",
			Status: RunStatusRunning, Mode: ModeRun, StartedAt: time.Now(), DefinitionHash: first.DefinitionHash}); err != nil {
			t.Fatal(err)
		}
		in.RunIDOverride = "run_r"
		in.resume, in.resumeDefinitionJSON, in.resumeDefinitionHash = true, first.DefinitionJSON, first.DefinitionHash
		r.want(in, "", ActingForUnknown)
	})
}

// Everybody known behind a chain counts. One origin and the person who started
// the run are all the host carries.
func TestActingFor_PeopleBehindAChain(t *testing.T) {
	setup := func(t *testing.T) (*actingForRig, *Pipeline) {
		r := newActingForRig(t)
		r.origin("o-mia", "mia")
		r.origin("o-mia-2", "mia")
		r.origin("o-bob", "bob")
		r.save("page", named(pageStepDSL, "Page"), AuthoredViaAgent, "o-bob")
		return r, r.save("caller", named(callStepDSL, "page"), AuthoredViaAgent, "o-mia")
	}
	manual := func(p *Pipeline, user string) RunInput {
		return RunInput{PipelineID: p.ID, TriggeredVia: TriggeredViaManual, InvokingUserID: user}
	}
	t.Run("called routine from another person's chat", func(t *testing.T) {
		r, caller := setup(t)
		r.want(r.schedule(caller, nil, ScheduleCreatorHuman, ""), "o-mia", ActingForUnknown)
		r.want(manual(caller, "mia"), "o-mia", ActingForUnknown)
	})
	t.Run("the other person started it", func(t *testing.T) {
		r, caller := setup(t)
		r.want(manual(caller, "bob"), "o-mia", "user:bob")
	})
	t.Run("the same person's other chat", func(t *testing.T) {
		r, caller := setup(t)
		r.save("page", named(pageStepDSL, "Page 2"), AuthoredViaAgent, "o-mia-2")
		r.want(r.schedule(caller, nil, ScheduleCreatorHuman, ""), "o-mia", ActingForUnattended)
	})
	t.Run("only the called routine has a chat", func(t *testing.T) {
		r, _ := setup(t)
		plain := r.save("plain", named(callStepDSL, "page"), AuthoredViaUser, "")
		r.want(r.schedule(plain, nil, ScheduleCreatorHuman, ""), "o-bob", ActingForUnattended)
		r.want(manual(plain, "mia"), "o-bob", "user:mia")
	})
	t.Run("the called routine's person has left", func(t *testing.T) {
		r, caller := setup(t)
		r.sql(`UPDATE users SET suspended_at = '2026-12-22T00:00:00Z' WHERE id = 'bob'`)
		r.want(manual(caller, "mia"), "o-mia", ActingForUnknown)
	})
	t.Run("a chat starts another person's routine", func(t *testing.T) {
		r, _ := setup(t)
		p, err := r.store.GetBySlug(context.Background(), "ws_test", "page")
		if err != nil {
			t.Fatal(err)
		}
		r.want(RunInput{PipelineID: p.ID, TriggeredVia: TriggeredViaCallPipeline, ChatOriginID: "o-mia"}, "o-mia", ActingForUnknown)
		r.want(RunInput{PipelineID: p.ID, TriggeredVia: TriggeredViaCallPipeline, ChatOriginID: "o-bob"}, "o-bob", "")
		// An agent that names no run: whoever asked it is unknown.
		r.want(RunInput{PipelineID: p.ID, TriggeredVia: TriggeredViaCallPipeline}, "o-bob", ActingForUnknown)
	})
}

// A schedule vouches for nobody being behind its runs only when a person saved
// it, and saved it before the occurrence came due.
func TestActingFor_ScheduleCreator(t *testing.T) {
	setup := func(t *testing.T) (*actingForRig, *Pipeline) {
		r := newActingForRig(t)
		r.origin("o-mia", "mia")
		return r, r.save("page", named(pageStepDSL, "Page"), AuthoredViaUser, "")
	}
	for name, tc := range map[string]struct{ kind, origin, want string }{
		"person":              {ScheduleCreatorHuman, "", ActingForUnattended},
		"agent":               {ScheduleCreatorAgent, "", ActingForUnknown},
		"agent with its chat": {ScheduleCreatorAgent, "o-mia", ""},
		"not recorded":        {"", "", ActingForUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			r, p := setup(t)
			r.want(r.schedule(p, nil, tc.kind, tc.origin), tc.origin, tc.want)
		})
	}
	t.Run("occurrence already queued", func(t *testing.T) {
		r, p := setup(t)
		in := r.schedule(p, nil, ScheduleCreatorAgent, "")
		pending := NewPendingRunStore(r.db)
		if _, _, err := pending.Enqueue(context.Background(), PendingRun{ID: "pnd", WorkspaceID: "ws_test", PipelineID: p.ID, PipelineSlug: "page",
			RunID: NewRunID(), DueAt: in.DueAt, FireAt: time.Now().Add(-time.Minute), TriggeredVia: TriggeredViaSchedule, TriggeredByID: "sch"}); err != nil {
			t.Fatal(err)
		}
		// A person taking the schedule over later does not cover what waits.
		r.sql(`UPDATE pipeline_schedules SET creator_kind = 'human', creator_user_id = 'mia', creator_set_at = '2026-12-22T12:00:00Z'`)
		due, err := pending.DueRuns(context.Background(), time.Now(), 1)
		if err != nil || len(due) != 1 {
			t.Fatalf("due: %+v, %v", due, err)
		}
		NewPendingRunDispatcher(pending, r.exec, nil).fireOne(context.Background(), due[0])
		if len(r.actions.seen) != 1 || r.actions.seen[0].ActingFor != ActingForUnknown {
			t.Fatalf("page steps: %+v", r.actions.seen)
		}
	})
	t.Run("delayed start nobody is recorded for", func(t *testing.T) {
		r, p := setup(t)
		r.want(RunInput{PipelineID: p.ID, TriggeredVia: TriggeredViaSchedule, TriggeredByID: "pnd_1"}, "", ActingForUnknown)
	})
	t.Run("automation", func(t *testing.T) {
		r, p := setup(t)
		r.want(RunInput{PipelineID: p.ID, TriggeredVia: TriggeredViaAutomation, TriggeredByID: "aut"}, "", ActingForUnknown)
	})
	t.Run("person since erased", func(t *testing.T) {
		in := RunInput{InvocationAuthority: RoutineBatchAuthority, TriggeredVia: TriggeredViaSchedule, TriggeredByID: "sch"}
		if got := actingFor(in); got != ActingForUnknown {
			t.Fatalf("acting for %q", got)
		}
	})
}
