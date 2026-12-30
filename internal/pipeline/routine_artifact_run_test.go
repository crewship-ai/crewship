package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// #5339 review: a routine step gets an artifact run capability only when a
// person started the routine directly. An agent starting a saved routine
// (call_pipeline, /internal/pipelines/run), a schedule (whoever created it),
// a webhook or an automation never does: otherwise agent A could borrow
// agent B's standing access and a fresh read cap per call (§7.1c item 8).
func routineArtifactDB(t *testing.T) *database.DB {
	t.Helper()
	db := testutil.MigratedDB(t)
	for _, q := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('ws_art','Art','art')`,
		`INSERT INTO crews(id,workspace_id,name,slug,network_mode,container_memory_mb,container_cpus) VALUES('crew_art','ws_art','Crew','crew-art','free',4096,2.0)`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug,agent_role,status,cli_adapter,tool_profile,timeout_seconds,memory_enabled) VALUES('agent_b','ws_art','crew_art','B','agent-b','AGENT','IDLE','CLAUDE_CODE','CODING',1800,0)`,
		`INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('art-flag','ff_artifact_agent_access_modes','ws_art',1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	return db
}

func TestRoutineArtifactRun_OnlyAPersonStartedRoutineGetsACapability(t *testing.T) {
	human := AgentStepRequest{WorkspaceID: "ws_art", PipelineID: "p", StepID: "s", InvokingUserID: "user_1", InvocationAuthority: RoutineRunAuthority, TriggeredVia: TriggeredViaManual}
	cases := map[string]struct {
		edit func(*AgentStepRequest)
		want bool
	}{
		"person, manual":          {func(*AgentStepRequest) {}, true},
		"person, batch":           {func(r *AgentStepRequest) { r.InvocationAuthority = RoutineBatchAuthority }, true},
		"person, default trigger": {func(r *AgentStepRequest) { r.TriggeredVia = "" }, true},
		"agent call_pipeline": {func(r *AgentStepRequest) {
			r.InvokingUserID, r.InvocationAuthority, r.InvokingAgentID, r.TriggeredVia = "", "", "agent_a", TriggeredViaCallPipeline
		}, false},
		"nested call_pipeline of a person": {func(r *AgentStepRequest) {
			r.InvokingAgentID, r.TriggeredVia = "agent_author", TriggeredViaCallPipeline
		}, false},
		"call_pipeline carrying a person and admission": {func(r *AgentStepRequest) { r.TriggeredVia = TriggeredViaCallPipeline }, false},
		"agent invoker":                        {func(r *AgentStepRequest) { r.InvokingAgentID = "agent_a" }, false},
		"agent-authored routine a person runs": {func(r *AgentStepRequest) { r.AuthorAgentID = "agent_lead" }, false},
		"schedule": {func(r *AgentStepRequest) {
			r.InvokingUserID, r.InvocationAuthority, r.TriggeredVia = "", "", TriggeredViaSchedule
		}, false},
		"schedule claiming a person": {func(r *AgentStepRequest) { r.TriggeredVia = TriggeredViaSchedule }, false},
		"schedule attribution without the host's fire": {func(r *AgentStepRequest) {
			r.TriggeredVia, r.TriggeredByID = TriggeredViaSchedule, "sched_human"
		}, false},
		"webhook": {func(r *AgentStepRequest) {
			r.InvokingUserID, r.InvocationAuthority, r.TriggeredVia = "", "", TriggeredViaWebhook
		}, false},
		"automation": {func(r *AgentStepRequest) {
			r.InvokingUserID, r.InvocationAuthority, r.TriggeredVia = "", "", TriggeredViaAutomation
		}, false},
		"wake check":                 {func(r *AgentStepRequest) { r.TriggeredVia = TriggeredViaWakeCheck }, false},
		"person without admission":   {func(r *AgentStepRequest) { r.InvocationAuthority = "" }, false},
		"admission without a person": {func(r *AgentStepRequest) { r.InvokingUserID = "" }, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db := routineArtifactDB(t)
			req := human
			tc.edit(&req)
			capability, end := recordRoutineArtifactRun(t.Context(), db.DB, nil, nil, req, "crew_art", "agent_b", "run_"+strings.ReplaceAll(name, " ", "_"), 10*time.Minute)
			defer end()
			var rows int
			if err := db.QueryRow(`SELECT count(*) FROM artifact_unattended_runs`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if got := capability != ""; got != tc.want || (rows == 1) != tc.want {
				t.Fatalf("capability=%v rows=%d, want %v", got, rows, tc.want)
			}
		})
	}
}

// The capability lives as long as the run may (its timeout plus slack, at
// most the 2-hour bound), not a fixed guess.
func TestRoutineArtifactRun_TTLFollowsTheRunTimeout(t *testing.T) {
	db := routineArtifactDB(t)
	req := AgentStepRequest{WorkspaceID: "ws_art", InvokingUserID: "user_1", InvocationAuthority: RoutineRunAuthority, TriggeredVia: TriggeredViaManual}
	for runID, timeout := range map[string]time.Duration{"run_ttl_90m": 90 * time.Minute, "run_ttl_zero": 0, "run_ttl_5h": 5 * time.Hour} {
		if c, _ := recordRoutineArtifactRun(t.Context(), db.DB, nil, nil, req, "crew_art", "agent_b", runID, timeout); c == "" {
			t.Fatal(runID, "not recorded")
		}
	}
	for runID, want := range map[string]time.Duration{"run_ttl_90m": 95 * time.Minute, "run_ttl_zero": 2 * time.Hour, "run_ttl_5h": 2 * time.Hour} {
		var created, expires string
		if err := db.QueryRow(`SELECT created_at,expires_at FROM artifact_unattended_runs WHERE run_id=?`, runID).Scan(&created, &expires); err != nil {
			t.Fatal(err)
		}
		c, _ := time.Parse(time.RFC3339Nano, created)
		e, _ := time.Parse(time.RFC3339Nano, expires)
		if got := e.Sub(c); got != want {
			t.Fatalf("%s ttl %s, want %s", runID, got, want)
		}
	}
}

// The executor hands each step the run's real starter, trigger and author
// (round-2 review): a schedule (including a person's "run now" of one), a
// person's nested call_pipeline step and an agent-authored routine reach the
// runner as what they are, and only the person's own manual run records.
func TestRoutineArtifactRun_ExecutorCarriesTheStarter(t *testing.T) {
	const childDSL = `{"dsl_version":"1.0","name":"artifact-child","steps":[{"id":"c1","type":"agent_run","agent_slug":"s_c","prompt":"child"}]}`
	const parentDSL = `{"dsl_version":"1.0","name":"artifact-parent","steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"artifact-child"}]}`
	cases := []struct {
		name        string
		dsl         string
		author      string
		in          RunInput
		wantVia     TriggeredVia
		wantRecords bool
	}{
		{"manual run by a person", resumeLinearDSL, "", RunInput{InvokingUserID: "human", InvocationAuthority: RoutineRunAuthority, TriggeredVia: TriggeredViaManual}, TriggeredViaManual, true},
		{"schedule", resumeLinearDSL, "", RunInput{TriggeredVia: TriggeredViaSchedule, TriggeredByID: "sched_1"}, TriggeredViaSchedule, false},
		{"schedule run now by a person", resumeLinearDSL, "", RunInput{InvokingUserID: "human", InvocationAuthority: RoutineBatchAuthority, TriggeredVia: TriggeredViaSchedule, TriggeredByID: "sched_1"}, TriggeredViaSchedule, false},
		{"replay of a run that is not recorded", fixedTextDSL, "", RunInput{InvokingUserID: "human", InvocationAuthority: RoutineBatchAuthority, TriggeredVia: TriggeredViaManual, IsReplay: true}, TriggeredViaManual, false},
		{"person's run, nested call_pipeline step", parentDSL, "", RunInput{InvokingUserID: "human", InvocationAuthority: RoutineRunAuthority, TriggeredVia: TriggeredViaManual}, TriggeredViaCallPipeline, false},
		{"agent-authored routine a person runs", resumeLinearDSL, "agent_lead", RunInput{InvokingUserID: "human", InvocationAuthority: RoutineRunAuthority, TriggeredVia: TriggeredViaManual}, TriggeredViaManual, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openFactoryTestDB(t)
			defer db.Close()
			mustExec(t, db, `INSERT INTO users(id) VALUES('human')`)
			mustExec(t, db, `CREATE TABLE workspace_members (workspace_id TEXT, user_id TEXT, access_mode TEXT NOT NULL DEFAULT 'trusted', role TEXT NOT NULL DEFAULT 'MANAGER', capabilities TEXT)`)
			mustExec(t, db, `INSERT INTO workspace_members(workspace_id,user_id) VALUES ('ws_test','human')`)
			mustExec(t, db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('sched_1','ws_test','daily','p','0 9 * * *')`)
			mock := newMockRunner()
			deps := fullExecutorDeps(t, db, mock)
			child := fakePipeline(t, "artifact-child", childDSL, "crew_a", "", deps.Store)
			p := fakePipeline(t, "artifact-routine", tc.dsl, "crew_a", tc.author, deps.Store)
			exec := NewWiredExecutor(deps).WithPipelineResolver(pipeResolverFn(func(_ context.Context, _, slug string) (*Pipeline, error) {
				if slug == "artifact-child" {
					return child, nil
				}
				return nil, ErrNotFound
			}))
			in := tc.in
			in.PipelineID, in.WorkspaceID, in.Mode = p.ID, "ws_test", ModeRun
			if in.IsReplay {
				in.ReplayOf = "original"
			}
			if res, err := exec.Run(t.Context(), in); err != nil || res.Status != "COMPLETED" {
				t.Fatalf("run: %+v %v", res, err)
			}
			if len(mock.calls) == 0 {
				t.Fatal("no step ran")
			}
			if want := map[bool]int{true: 3, false: 1}[tc.dsl != parentDSL]; len(mock.calls) != want {
				t.Fatalf("%d steps ran, want %d", len(mock.calls), want)
			}
			adb := routineArtifactDB(t)
			for i, c := range mock.calls {
				if c.TriggeredVia != tc.wantVia || c.InvokingUserID != tc.in.InvokingUserID || c.InvocationAuthority != tc.in.InvocationAuthority || c.AuthorAgentID != tc.author || c.InvokingAgentID != "" {
					t.Fatalf("step %d reached the runner as %+v", i, c)
				}
				c.WorkspaceID = "ws_art" // the recording fixture's flagged workspace
				capability, end := recordRoutineArtifactRun(t.Context(), adb.DB, nil, nil, c, "crew_art", "agent_b", fmt.Sprintf("run_%d", i), 10*time.Minute)
				end()
				if (capability != "") != tc.wantRecords {
					t.Fatalf("step %d: capability=%v, want %v", i, capability != "", tc.wantRecords)
				}
			}
		})
	}
}

// A schedule's own fire reaches artifacts only when a person created or last
// changed what the schedule runs and, at this run, still holds that same
// membership with a MANAGER+ role, is trusted, is not suspended and has not
// had their access revoked since (#5339 owner decision A, review round 3). An
// agent-saved or legacy schedule never does; a person saving it again
// restores it. The journal names one generic reason for a person's standing,
// names the schedule only when the host vouched for the fire, and says it
// once per fire.
func TestRoutineArtifactRun_ScheduleCreatorDecidesAtEveryRun(t *testing.T) {
	db := routineArtifactDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email,full_name) VALUES('human_1','h1@ex.com','H1'),('human_2','h2@ex.com','H2')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m1','ws_art','human_1','MANAGER','trusted'),('m2','ws_art','human_2','ADMIN','trusted')`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pipe_art','ws_art','art','art','{}','h'),('pipe_other','ws_art','other','other','{}','h')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	store := NewScheduleStore(db.DB)
	saveTo := func(id, target, kind, user string) *Schedule {
		t.Helper()
		sched, err := store.Save(t.Context(), SaveScheduleInput{ID: id, WorkspaceID: "ws_art", Name: "s", TargetPipelineID: target, CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, CreatorKind: kind, CreatorUserID: user})
		if err != nil {
			t.Fatal(err)
		}
		return sched
	}
	save := func(id, kind, user string) *Schedule { t.Helper(); return saveTo(id, "pipe_art", kind, user) }
	emitter := &captureEmitter{}
	n := 0
	step := func(req AgentStepRequest) (bool, []journal.Entry) {
		t.Helper()
		n++
		before := len(emitter.entries)
		capability, end := recordRoutineArtifactRun(t.Context(), db.DB, nil, emitter, req, "crew_art", "agent_b", fmt.Sprintf("run_sched_%d", n), 10*time.Minute)
		end()
		return capability != "", emitter.entries[before:]
	}
	fireReq := func(sched *Schedule, vouched bool) AgentStepRequest {
		req := AgentStepRequest{WorkspaceID: "ws_art", PipelineID: "pipe_art", PipelineRunID: fmt.Sprintf("prun_%d", n+1), StepID: "s", TriggeredVia: TriggeredViaSchedule, TriggeredByID: sched.ID}
		if vouched {
			req.ArtifactScheduleID = sched.ID
		}
		return req
	}
	fire := func(sched *Schedule, vouched bool) (bool, []journal.Entry) {
		t.Helper()
		return step(fireReq(sched, vouched))
	}
	reason := func(t *testing.T, entries []journal.Entry, want string) {
		t.Helper()
		if len(entries) != 1 || entries[0].Type != EntryArtifactRunCapabilityWithheld || entries[0].Payload["reason"] != want {
			t.Fatalf("journal %+v, want one %s entry with reason %s", entries, EntryArtifactRunCapabilityWithheld, want)
		}
		for k, v := range entries[0].Payload {
			if k == "detail" || strings.Contains(fmt.Sprint(v), "suspend") || strings.Contains(fmt.Sprint(v), "revoked") || strings.Contains(fmt.Sprint(v), "restricted") {
				t.Fatalf("journal payload %s=%v says more than the generic reason", k, v)
			}
		}
	}
	refused := func(t *testing.T, sched *Schedule, want string) {
		t.Helper()
		ok, entries := fire(sched, true)
		if ok {
			t.Fatalf("got a capability, want refusal %s", want)
		}
		reason(t, entries, want)
		if entries[0].Payload["schedule_id"] != sched.ID {
			t.Fatalf("a vouched fire's journal names schedule %v, want %s", entries[0].Payload["schedule_id"], sched.ID)
		}
	}
	admitted := func(t *testing.T, sched *Schedule, why string) {
		t.Helper()
		if ok, entries := fire(sched, true); !ok || len(entries) != 0 {
			t.Fatalf("%s: capability=%v journal=%+v", why, ok, entries)
		}
	}

	human := save("", ScheduleCreatorHuman, "human_1")
	if human.CreatorKind != ScheduleCreatorHuman || human.CreatorUserID != "human_1" || human.CreatorSetAt == "" {
		t.Fatalf("creator not stored: %+v", human)
	}
	admitted(t, human, "a person's schedule fire")
	var trigger, source string
	if err := db.QueryRow(`SELECT trigger_type,source_ref FROM artifact_unattended_runs WHERE run_id='run_sched_1'`).Scan(&trigger, &source); err != nil || trigger != "SCHEDULED" || source != "schedule:"+human.ID+"/routine:pipe_art/s" {
		t.Fatalf("recorded as %q %q %v", trigger, source, err)
	}

	t.Run("an unvouched claim is refused and its claimed schedule is not journaled", func(t *testing.T) {
		ok, entries := fire(human, false)
		if ok {
			t.Fatal("a schedule attribution the host did not vouch for got a capability")
		}
		reason(t, entries, withheldScheduleUnverified)
		if _, named := entries[0].Payload["schedule_id"]; named {
			t.Fatalf("an unverified fire's journal names the caller's schedule id: %+v", entries[0].Payload)
		}
	})
	t.Run("the marker must be the schedule the fire claims", func(t *testing.T) {
		other := save("", ScheduleCreatorHuman, "human_1")
		req := fireReq(human, true)
		req.ArtifactScheduleID = other.ID
		ok, entries := step(req)
		if ok {
			t.Fatal("a fire marked for another schedule got a capability")
		}
		reason(t, entries, withheldScheduleUnverified)
	})
	t.Run("a schedule that targets another routine is refused", func(t *testing.T) {
		refused(t, saveTo("", "pipe_other", ScheduleCreatorHuman, "human_1"), withheldScheduleTarget)
	})
	t.Run("an agent invoker or an agent author is refused on the schedule path", func(t *testing.T) {
		for name, edit := range map[string]func(*AgentStepRequest){
			"agent invoker": func(r *AgentStepRequest) { r.InvokingAgentID = "agent_a" },
			"agent author":  func(r *AgentStepRequest) { r.AuthorAgentID = "agent_lead" },
		} {
			req := fireReq(human, true)
			edit(&req)
			if ok, _ := step(req); ok {
				t.Fatalf("%s: a vouched person's schedule fire got a capability", name)
			}
		}
		// The agent author is decided by the same check the list shows, so
		// the fire says why.
		req := fireReq(human, true)
		req.AuthorAgentID = "agent_lead"
		_, entries := step(req)
		reason(t, entries, withheldScheduleRoutineAgent)
	})
	t.Run("an agent's or an unknown creator vouches for nothing", func(t *testing.T) {
		agent := save("", ScheduleCreatorAgent, "human_2")
		if agent.CreatorUserID != "" {
			t.Fatalf("an agent's save kept a user id: %+v", agent)
		}
		refused(t, agent, withheldScheduleCreatorAgent)
		legacy := save("", "", "")
		refused(t, legacy, withheldScheduleCreatorLegacy)
		save(legacy.ID, ScheduleCreatorHuman, "human_2")
		admitted(t, legacy, "a person's re-save")
		save(legacy.ID, ScheduleCreatorAgent, "")
		refused(t, legacy, withheldScheduleCreatorAgent)
	})
	t.Run("suspended", func(t *testing.T) {
		mustExec(t, db.DB, `UPDATE users SET suspended_at=datetime('now') WHERE id='human_1'`)
		refused(t, human, withheldScheduleStanding)
		mustExec(t, db.DB, `UPDATE users SET suspended_at=NULL WHERE id='human_1'`)
		admitted(t, human, "unsuspended")
	})
	t.Run("access revoked after the save, not before", func(t *testing.T) {
		revokeAt := func(at time.Time) {
			t.Helper()
			if _, err := db.Exec(`UPDATE users SET access_revoked_at=? WHERE id='human_1'`, at.Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
		}
		revokeAt(time.Now().UTC().Add(time.Second))
		refused(t, human, withheldScheduleStanding)
		revokeAt(time.Now().UTC().Add(-time.Hour))
		admitted(t, human, "a revocation older than the save")
		var setAt string
		if err := db.QueryRow(`SELECT creator_set_at FROM pipeline_schedules WHERE id=?`, human.ID).Scan(&setAt); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db.DB, `UPDATE users SET access_revoked_at='`+setAt+`' WHERE id='human_1'`)
		refused(t, human, withheldScheduleStanding) // the same instant counts as after
		mustExec(t, db.DB, `UPDATE users SET access_revoked_at='not a time' WHERE id='human_1'`)
		refused(t, human, withheldScheduleStanding) // unreadable counts as revoked
		mustExec(t, db.DB, `UPDATE users SET access_revoked_at=NULL WHERE id='human_1'`)
	})
	t.Run("a role that can no longer create schedules", func(t *testing.T) {
		mustExec(t, db.DB, `UPDATE workspace_members SET role='MEMBER' WHERE id='m1'`)
		refused(t, human, withheldScheduleStanding)
		mustExec(t, db.DB, `UPDATE workspace_members SET role='OWNER' WHERE id='m1'`)
		admitted(t, human, "an owner")
		mustExec(t, db.DB, `UPDATE workspace_members SET role='MANAGER' WHERE id='m1'`)
	})
	t.Run("a restricted member", func(t *testing.T) {
		mustExec(t, db.DB, `UPDATE workspace_members SET access_mode='restricted' WHERE id='m1'`)
		refused(t, human, withheldScheduleStanding)
		mustExec(t, db.DB, `UPDATE workspace_members SET access_mode='trusted' WHERE id='m1'`)
	})
	t.Run("leaving, and leaving and rejoining", func(t *testing.T) {
		mustExec(t, db.DB, `DELETE FROM workspace_members WHERE id='m1'`)
		refused(t, human, withheldScheduleStanding)
		mustExec(t, db.DB, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m1b','ws_art','human_1','MANAGER','trusted')`)
		refused(t, human, withheldScheduleStanding)
		save(human.ID, ScheduleCreatorHuman, "human_1")
		admitted(t, human, "a save by the rejoined member")
	})
	t.Run("one journal entry per fire, not per step", func(t *testing.T) {
		mustExec(t, db.DB, `UPDATE users SET suspended_at=datetime('now') WHERE id='human_1'`)
		req := fireReq(human, true)
		_, first := step(req)
		req.StepID = "s2"
		_, second := step(req)
		if len(first) != 1 || len(second) != 0 {
			t.Fatalf("one fire, two refused steps journaled %d and %d entries, want 1 and 0", len(first), len(second))
		}
		mustExec(t, db.DB, `UPDATE users SET suspended_at=NULL WHERE id='human_1'`)
	})
	t.Run("flag off: nothing is read, recorded or journaled", func(t *testing.T) {
		var logs strings.Builder
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		mustExec(t, db.DB, `ALTER TABLE pipeline_schedules RENAME TO pipeline_schedules_away`)
		defer mustExec(t, db.DB, `ALTER TABLE pipeline_schedules_away RENAME TO pipeline_schedules`)
		probe := func() (string, []journal.Entry) {
			logs.Reset()
			before := len(emitter.entries)
			n++
			capability, end := recordRoutineArtifactRun(t.Context(), db.DB, logger, emitter, fireReq(human, true), "crew_art", "agent_b", fmt.Sprintf("run_sched_%d", n), 10*time.Minute)
			end()
			if capability != "" {
				t.Fatal("a capability without its schedule table")
			}
			return logs.String(), emitter.entries[before:]
		}
		if out, _ := probe(); !strings.Contains(out, "admission failed") {
			t.Fatalf("flag on, the probe must reach the schedule table; log %q", out)
		}
		mustExec(t, db.DB, `UPDATE feature_flag_overrides SET enabled=0 WHERE id='art-flag'`)
		if out, entries := probe(); out != "" || len(entries) != 0 {
			t.Fatalf("flag off: log %q journal %+v", out, entries)
		}
	})
}

// The cron scheduler vouches for its own fire, so the step sees the schedule
// it belongs to; a nested call_pipeline step of that fire does not.
func TestRoutineArtifactRun_SchedulerVouchesForItsOwnFire(t *testing.T) {
	db := openPinningTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	mustExec(t, db, `CREATE TABLE IF NOT EXISTS workspace_members (id TEXT PRIMARY KEY, workspace_id TEXT, user_id TEXT, role TEXT, access_mode TEXT)`)
	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m_human','ws_test','human','MANAGER','trusted')`)
	// Saving a person's schedule looks up the agents its steps name.
	for _, column := range []string{"workspace_id", "slug", "deleted_at"} {
		mustExec(t, db, `ALTER TABLE agents ADD COLUMN `+column+` TEXT`)
	}
	mock := newMockRunner()
	deps := fullExecutorDeps(t, db, mock)
	store := NewScheduleStore(db)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	scheduler := NewPipelineScheduler(store, deps.Store, NewWiredExecutor(deps), logger)
	p := fakePipeline(t, "artifact-cron", resumeLinearDSL, "crew_a", "", deps.Store)
	sched, err := store.Save(t.Context(), SaveScheduleInput{WorkspaceID: "ws_test", Name: "cron", TargetPipelineID: p.ID, CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, CreatorKind: ScheduleCreatorHuman, CreatorUserID: "human"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetByID(t.Context(), sched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CreatorKind != ScheduleCreatorHuman || got.CreatorUserID != "human" {
		t.Fatalf("creator not stored: %+v", got)
	}
	due := time.Now().Add(-time.Minute).UTC()
	got.NextRunAt = &due
	scheduler.fireOne(t.Context(), got)
	if len(mock.calls) == 0 {
		t.Fatal("no step ran")
	}
	for _, c := range mock.calls {
		if c.TriggeredVia != TriggeredViaSchedule || c.TriggeredByID != sched.ID || c.ArtifactScheduleID != sched.ID {
			t.Fatalf("scheduled step reached the runner as %+v", c)
		}
	}
}

// ScheduleAccess.Stopped is the one standing check behind both the fire and
// the schedule's shown state: each way a creator stops vouching has its own
// reason, and a person's change of what the schedule runs (a fresh creator
// write) restores a schedule stopped by a revocation (owner decision for
// #5356).
func TestScheduleCreatorStopped_EachReasonAndRestore(t *testing.T) {
	db := routineArtifactDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email,full_name) VALUES('u_s','s@ex.com','S')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m_s','ws_art','u_s','MANAGER','trusted')`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pipe_s','ws_art','s','s','{}','h')`,
	} {
		mustExec(t, db.DB, q)
	}
	store := NewScheduleStore(db.DB)
	save := func(id, kind, user string) *Schedule {
		t.Helper()
		s, err := store.Save(t.Context(), SaveScheduleInput{ID: id, WorkspaceID: "ws_art", Name: "s", TargetPipelineID: "pipe_s", CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, CreatorKind: kind, CreatorUserID: user})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	stopped := func(s *Schedule) string {
		t.Helper()
		got, err := store.GetByID(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		reason, err := NewScheduleAccess(db.DB, "ws_art").Stopped(t.Context(), CreatorOf(db.DB, got), "")
		if err != nil {
			t.Fatal(err)
		}
		return reason
	}
	fires := func(s *Schedule) bool {
		t.Helper()
		req := AgentStepRequest{WorkspaceID: "ws_art", PipelineID: "pipe_s", StepID: "s", TriggeredVia: TriggeredViaSchedule, TriggeredByID: s.ID, ArtifactScheduleID: s.ID}
		_, _, _, ok, err := routineArtifactAdmission(t.Context(), db.DB, req)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	human := save("", ScheduleCreatorHuman, "u_s")
	if got := stopped(human); got != "" || !fires(human) {
		t.Fatalf("a good-standing creator's schedule: stopped=%q fires=%v", got, fires(human))
	}
	for _, tc := range []struct {
		name, set, undo, want string
	}{
		{"suspended", `UPDATE users SET suspended_at=datetime('now') WHERE id='u_s'`, `UPDATE users SET suspended_at=NULL WHERE id='u_s'`, ScheduleStoppedSuspended},
		{"role", `UPDATE workspace_members SET role='MEMBER' WHERE id='m_s'`, `UPDATE workspace_members SET role='MANAGER' WHERE id='m_s'`, ScheduleStoppedRole},
		{"restricted", `UPDATE workspace_members SET access_mode='restricted' WHERE id='m_s'`, `UPDATE workspace_members SET access_mode='trusted' WHERE id='m_s'`, ScheduleStoppedRestricted},
		{"revoked", `UPDATE users SET access_revoked_at='2999-01-01T00:00:00Z' WHERE id='u_s'`, `UPDATE users SET access_revoked_at=NULL WHERE id='u_s'`, ScheduleStoppedAccessRevoked},
	} {
		mustExec(t, db.DB, tc.set)
		if got := stopped(human); got != tc.want || fires(human) {
			t.Fatalf("%s: stopped=%q fires=%v, want %q and no fire", tc.name, got, fires(human), tc.want)
		}
		mustExec(t, db.DB, tc.undo)
	}
	if got := stopped(save("", ScheduleCreatorAgent, "")); got != ScheduleStoppedAgentCreated {
		t.Fatalf("agent-saved: %q", got)
	}
	if got := stopped(save("", "", "")); got != ScheduleStoppedCreatorUnknown {
		t.Fatalf("legacy: %q", got)
	}
	// A human creator saved before membership was recorded is legacy too,
	// not "no longer a member": nothing says they ever left.
	noMember := CreatorOf(db.DB, human)
	noMember.MemberID = ""
	if got, err := NewScheduleAccess(db.DB, "ws_art").Stopped(t.Context(), noMember, ""); err != nil || got != ScheduleStoppedCreatorUnknown {
		t.Fatalf("human without a recorded membership: %q %v", got, err)
	}
	// A routine an agent authored reaches nothing, whoever's schedule fires
	// it; that comes first and says nothing about the person.
	if got, err := NewScheduleAccess(db.DB, "ws_art").Stopped(t.Context(), CreatorOf(db.DB, human), "agent_lead"); err != nil || got != ScheduleStoppedRoutineAgentAuthored || ScheduleStoppedIsPersonal(got) {
		t.Fatalf("agent-authored routine: %q %v", got, err)
	}
	// One checker reads a creator's standing once, however many of their
	// schedules it is asked about.
	reads := 0
	access := NewScheduleAccess(countingQuerier{db.DB, &reads}, "ws_art")
	for range 3 {
		if got, err := access.Stopped(t.Context(), CreatorOf(db.DB, human), ""); err != nil || got != "" {
			t.Fatalf("cached standing: %q %v", got, err)
		}
	}
	if reads != 1 {
		t.Fatalf("three checks of one creator read standing %d times", reads)
	}

	// A revocation (revoke sessions, suspension, password recovery) stops the
	// schedule; the person changing it again, in good standing, restores it.
	revokedAt := time.Now().UTC()
	if _, err := db.Exec(`UPDATE users SET access_revoked_at=? WHERE id='u_s'`, revokedAt.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if got := stopped(human); got != ScheduleStoppedAccessRevoked || fires(human) {
		t.Fatalf("after the revocation: stopped=%q", got)
	}
	time.Sleep(2 * time.Millisecond)
	save(human.ID, ScheduleCreatorHuman, "u_s")
	if got := stopped(human); got != "" || !fires(human) {
		t.Fatalf("the creator's re-save did not restore it: stopped=%q fires=%v", got, fires(human))
	}

	mustExec(t, db.DB, `DELETE FROM workspace_members WHERE id='m_s'`)
	mustExec(t, db.DB, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m_s2','ws_art','u_s','MANAGER','trusted')`)
	if got := stopped(human); got != ScheduleStoppedNotMember {
		t.Fatalf("left and rejoined: %q", got)
	}
	// One checker (one list) keeps the person's old and new membership apart:
	// the schedule saved after rejoining vouches, the older one does not.
	rejoined := save("", ScheduleCreatorHuman, "u_s")
	shared := NewScheduleAccess(db.DB, "ws_art")
	for _, tc := range []struct {
		s    *Schedule
		want string
	}{{human, ScheduleStoppedNotMember}, {rejoined, ""}, {human, ScheduleStoppedNotMember}} {
		got, err := store.GetByID(t.Context(), tc.s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := shared.Stopped(t.Context(), CreatorOf(db.DB, got), ""); err != nil || r != tc.want {
			t.Fatalf("one checker, schedule %s: %q %v, want %q", tc.s.ID, r, err, tc.want)
		}
	}
	for reason, personal := range map[string]bool{ScheduleStoppedNotMember: true, ScheduleStoppedSuspended: true, ScheduleStoppedAccessRevoked: true, ScheduleStoppedRole: true, ScheduleStoppedRestricted: true, ScheduleStoppedAgentCreated: false, ScheduleStoppedCreatorUnknown: false, ScheduleStoppedChanged: false, ScheduleStoppedScript: false} {
		if ScheduleStoppedIsPersonal(reason) != personal {
			t.Errorf("ScheduleStoppedIsPersonal(%q) != %v", reason, personal)
		}
	}
}

// One shared checker caches a creator's raw standing, never one schedule's
// verdict: a revocation between two saves stops the older schedule and not
// the newer one, in either order. A failing standing read fails closed: the
// check returns the error and the fire mints no capability.
func TestScheduleAccess_CachesStandingNotVerdictAndFailsClosed(t *testing.T) {
	db := routineArtifactDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email,full_name) VALUES('u_c','c@ex.com','C')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m_c','ws_art','u_c','MANAGER','trusted')`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pipe_c','ws_art','c','c','{}','h')`,
	} {
		mustExec(t, db.DB, q)
	}
	store := NewScheduleStore(db.DB)
	save := func(setAt string) *Schedule {
		t.Helper()
		s, err := store.Save(t.Context(), SaveScheduleInput{WorkspaceID: "ws_art", Name: "c", TargetPipelineID: "pipe_c", CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, CreatorKind: ScheduleCreatorHuman, CreatorUserID: "u_c"})
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db.DB, `UPDATE pipeline_schedules SET creator_set_at='`+setAt+`' WHERE id='`+s.ID+`'`)
		got, err := store.GetByID(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := save("2026-01-01T00:00:00Z")
	after := save("2026-03-01T00:00:00Z")
	mustExec(t, db.DB, `UPDATE users SET access_revoked_at='2026-02-01T00:00:00Z' WHERE id='u_c'`)
	want := map[string]string{before.ID: ScheduleStoppedAccessRevoked, after.ID: ""}
	for name, order := range map[string][]*Schedule{"older first": {before, after}, "newer first": {after, before}} {
		shared := NewScheduleAccess(db.DB, "ws_art")
		for _, s := range order {
			if got, err := shared.Stopped(t.Context(), CreatorOf(db.DB, s), ""); err != nil || got != want[s.ID] {
				t.Fatalf("%s: schedule saved at %s: %q %v, want %q", name, s.CreatorSetAt, got, err, want[s.ID])
			}
		}
	}

	// The standing read fails: the check says so and admits nothing.
	closed := testutil.MigratedDB(t)
	_ = closed.Close()
	if got, err := NewScheduleAccess(closed.DB, "ws_art").Stopped(t.Context(), CreatorOf(db.DB, after), ""); err == nil || got != "" {
		t.Fatalf("a failing standing read: %q %v, want an error", got, err)
	}
	mustExec(t, db.DB, `ALTER TABLE users RENAME COLUMN access_revoked_at TO access_revoked_at_gone`)
	req := AgentStepRequest{WorkspaceID: "ws_art", PipelineID: "pipe_c", PipelineRunID: "prun_c", StepID: "s", TriggeredVia: TriggeredViaSchedule, TriggeredByID: after.ID, ArtifactScheduleID: after.ID}
	capability, end := recordRoutineArtifactRun(t.Context(), db.DB, nil, nil, req, "crew_art", "agent_b", "run_c", 10*time.Minute)
	end()
	var minted int
	if err := db.QueryRow(`SELECT COUNT(*) FROM artifact_unattended_runs WHERE run_id='run_c'`).Scan(&minted); err != nil {
		t.Fatal(err)
	}
	if capability != "" || minted != 0 {
		t.Fatalf("a fire whose standing read failed got capability=%q recorded=%d", capability, minted)
	}
}

type countingQuerier struct {
	q RowQuerier
	n *int
}

func (c countingQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	*c.n++
	return c.q.QueryRowContext(ctx, query, args...)
}

// The step's recorded start names the person who started the routine. Only the
// host's own schedule fire has none; a trigger the caller merely claimed, a
// deferred start and a nested routine keep the person.
func TestRoutineStepNamesThePersonWhoStartedIt(t *testing.T) {
	for name, tc := range map[string]struct {
		in   RunInput
		want any
	}{
		"own start":        {RunInput{InvokingUserID: "person", TriggeredVia: TriggeredViaManual}, "person"},
		"claimed schedule": {RunInput{InvokingUserID: "person", TriggeredVia: TriggeredViaSchedule, TriggeredByID: "psch_1"}, "person"},
		"schedule run now": {RunInput{InvokingUserID: "person", TriggeredVia: TriggeredViaSchedule, TriggeredByID: "psch_1", ArtifactScheduleID: "psch_1"}, nil},
		"cron":             {RunInput{TriggeredVia: TriggeredViaSchedule, TriggeredByID: "psch_1", ArtifactScheduleID: "psch_1"}, nil},
		"webhook":          {RunInput{TriggeredVia: TriggeredViaWebhook}, nil},
	} {
		nested := buildNestedRunInput(tc.in, &Pipeline{}, nil, nil, "parent", 0, nil, 1)
		for kind, in := range map[string]RunInput{"direct": tc.in, "nested": nested, "nested twice": buildNestedRunInput(nested, &Pipeline{}, nil, nil, "child", 0, nil, 2)} {
			got := routineStepMetadata(AgentStepRequest{PipelineRunID: "r", StartedByUserID: in.startedByUser()})
			if got[runauthority.StarterKey] != tc.want || got["pipeline_run_id"] != "r" {
				t.Errorf("%s, %s: %v", name, kind, got)
			}
		}
	}
}

// The creator vouches for the routine as they saved the schedule with it: a
// changed definition stops it until it is saved again, a pinned version is not
// touched by a newer one, and a run keeps the definition it started with.
func TestScheduleCreatorStopped_WhenTheRoutineChanges(t *testing.T) {
	db := routineArtifactDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email,full_name) VALUES('u_d','d@ex.com','D')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m_d','ws_art','u_d','MANAGER','trusted')`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pipe_d','ws_art','d','d','{}','h1')`,
		`INSERT INTO pipeline_versions(id,pipeline_id,version,definition_json,definition_hash,author_type,author_id) VALUES('pv_1','pipe_d',1,'{}','h1','user','u_d')`,
	} {
		mustExec(t, db.DB, q)
	}
	store := NewScheduleStore(db.DB)
	one := 1
	save := func(in SaveScheduleInput) *Schedule {
		t.Helper()
		in.WorkspaceID, in.Name, in.TargetPipelineID, in.CronExpr, in.Timezone, in.Enabled = "ws_art", "d", "pipe_d", "0 8 * * *", "UTC", true
		in.CreatorKind, in.CreatorUserID = ScheduleCreatorHuman, "u_d"
		s, err := store.Save(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	check := func(s *Schedule, run, want string) {
		t.Helper()
		got, err := store.GetByID(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run == "" {
			if reason, err := NewScheduleAccess(db.DB, "ws_art").Stopped(t.Context(), CreatorOf(db.DB, got), ""); err != nil || reason != want {
				t.Fatalf("stopped %q %v, want %q", reason, err, want)
			}
		}
		_, withheld, _, ok, err := routineArtifactAdmission(t.Context(), db.DB, AgentStepRequest{WorkspaceID: "ws_art", PipelineID: "pipe_d", PipelineRunID: run, StepID: "s", TriggeredVia: TriggeredViaSchedule, TriggeredByID: s.ID, ArtifactScheduleID: s.ID})
		if err != nil || ok != (want == "") || (withheld == withheldScheduleChanged) != (want == ScheduleStoppedChanged) {
			t.Fatalf("fire ok=%v withheld=%q %v, want %q", ok, withheld, err, want)
		}
	}
	head, pinned := save(SaveScheduleInput{}), save(SaveScheduleInput{TargetPipelineVersion: &one})
	check(head, "", "")
	check(pinned, "", "")
	mustExec(t, db.DB, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,definition_hash) VALUES('run_h1','ws_art','pipe_d','d','running','2026-12-24T00:00:00Z','h1'),('run_h2','ws_art','pipe_d','d','running','2026-12-24T00:00:00Z','h2')`)
	check(head, "run_h2", ScheduleStoppedChanged)
	mustExec(t, db.DB, `UPDATE pipelines SET definition_hash='h2' WHERE id='pipe_d'`)
	check(head, "", ScheduleStoppedChanged)
	check(pinned, "", "")
	check(head, "run_h1", "")
	// Renaming keeps the creator and what they vouched for.
	if _, err := store.Save(t.Context(), SaveScheduleInput{ID: head.ID, WorkspaceID: "ws_art", Name: "renamed", TargetPipelineID: "pipe_d", CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, KeepCreator: true}); err != nil {
		t.Fatal(err)
	}
	check(head, "", ScheduleStoppedChanged)
	save(SaveScheduleInput{ID: head.ID})
	check(head, "", "")
	mustExec(t, db.DB, `UPDATE pipeline_schedules SET creator_setup_sha256=NULL WHERE id='`+head.ID+`'`)
	check(head, "", ScheduleStoppedChanged)
}

// A replay counts as a person's own start only when what it repeats was one,
// through any number of replays. A replayed schedule fire reaches nothing.
func TestRoutineArtifactRun_AReplayedScheduleFireReachesNothing(t *testing.T) {
	db := routineArtifactDB(t)
	mustExec(t, db.DB, `INSERT INTO users(id,email,full_name) VALUES('u_r','r@ex.com','R')`)
	mustExec(t, db.DB, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pipe_r','ws_art','r','r','{}','h')`)
	add := func(id, via, person, replayOf string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,triggered_via,invoking_user_id,is_replay,replay_of) VALUES(?,'ws_art','pipe_r','r','completed','2026-12-24T00:00:00Z',?,NULLIF(?,''),?!='',NULLIF(?,''))`, id, via, person, replayOf, replayOf); err != nil {
			t.Fatal(err)
		}
	}
	add("by_person", "manual", "u_r", "")
	add("by_schedule", "schedule", "", "")
	add("by_run_now", "schedule", "u_r", "")
	add("by_webhook", "webhook", "", "")
	add("person_again", "manual", "u_r", "by_person")
	add("schedule_again", "manual", "u_r", "by_schedule")
	for original, want := range map[string]bool{"": true, "by_person": true, "person_again": true, "by_schedule": false, "by_run_now": false, "schedule_again": false, "by_webhook": false, "gone": false} {
		_, _, _, ok, err := routineArtifactAdmission(t.Context(), db.DB, AgentStepRequest{WorkspaceID: "ws_art", PipelineID: "pipe_r", StepID: "s", InvokingUserID: "u_r", InvocationAuthority: RoutineBatchAuthority, TriggeredVia: TriggeredViaManual, ReplayOf: original})
		if err != nil || ok != want {
			t.Errorf("replay of %q: %v %v, want %v", original, ok, err, want)
		}
	}
}

// The creator also vouches for the agents the routine runs, wherever its steps
// name them, and for the routines it calls. What cannot be told in advance
// reaches nothing.
func TestScheduleSetup_CoversAgentsAndCalledRoutines(t *testing.T) {
	db := routineArtifactDB(t)
	const step = `{"id":"%s","type":"agent_run","agent_slug":"%s","prompt":"p"}`
	agent := func(slug string) {
		mustExec(t, db.DB, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ag_`+slug+`','ws_art','crew_art','`+slug+`','`+slug+`')`)
	}
	for _, slug := range []string{"plain", "branch", "loop", "checker", "nested", "deep", "outside"} {
		agent(slug)
	}
	routine := func(slug, steps string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash,author_crew_id) VALUES(?,'ws_art',?,?,?,?,'crew_art')`, "p_"+slug, slug, slug, `{"steps":[`+steps+`]}`, "h_"+slug); err != nil {
			t.Fatal(err)
		}
	}
	routine("deepest", fmt.Sprintf(step, "d", "deep")+`,{"id":"back","type":"call_pipeline","pipeline_slug":"child"}`)
	routine("child", fmt.Sprintf(step, "n", "nested")+`,{"id":"d","type":"call_pipeline","pipeline_slug":"deepest"}`)
	routine("top", `{"id":"a","type":"agent_run","agent_slug":"plain","prompt":"p","outcomes":{"grader_agent_slug":"checker"}},
 {"id":"b","type":"agent_run","agent_slug":"branch","prompt":"p","if":"{{ inputs.x }}"},
 {"id":"c","type":"foreach","foreach":{"items":"[]","steps":[`+fmt.Sprintf(step, "l", "loop")+`]}},
 {"id":"e","type":"call_pipeline","pipeline_slug":"child"}`)
	routine("variable", fmt.Sprintf(step, "v", "{{ inputs.agent }}"))
	routine("missing", `{"id":"m","type":"call_pipeline","pipeline_slug":"gone"}`)
	for _, slug := range []string{"top", "variable", "missing"} {
		mustExec(t, db.DB, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('s_`+slug+`','ws_art','s','p_`+slug+`','0 9 * * *')`)
	}
	setup := func(id string) string {
		t.Helper()
		got, err := ScheduleSetup(t.Context(), db.DB, id, "")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, id := range []string{"s_variable", "s_missing"} {
		if got := setup(id); got != "" {
			t.Fatalf("%s: %q, want it unknown", id, got)
		}
	}
	// A script's file is not part of the definition: nobody vouches for it.
	for _, steps := range []string{
		`{"id":"x","type":"script","script":{"path":"scripts/a.py"}}`,
		`{"id":"x","type":"foreach","foreach":{"items":"[]","steps":[{"id":"y","type":"script","script":{"path":"scripts/a.py"}}]}}`,
		`{"id":"x","type":"call_pipeline","pipeline_slug":"scripted"}`,
	} {
		mustExec(t, db.DB, `DELETE FROM pipeline_schedules WHERE id='s_script'`)
		mustExec(t, db.DB, `DELETE FROM pipelines WHERE slug IN ('script','scripted')`)
		routine("scripted", `{"id":"z","type":"script","script":{"path":"scripts/a.py"}}`)
		routine("script", fmt.Sprintf(step, "p", "plain")+","+steps)
		mustExec(t, db.DB, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('s_script','ws_art','s','p_script','0 9 * * *')`)
		if got, err := ScheduleSetup(t.Context(), db.DB, "s_script", ""); !errors.Is(err, ErrSetupScript) || got != "" {
			t.Fatalf("%s: %q %v", steps, got, err)
		}
	}
	last := setup("s_top")
	if last == "" || setup("s_top") != last {
		t.Fatal("the setup is unknown or not stable")
	}
	for _, slug := range []string{"plain", "branch", "loop", "checker", "nested", "deep"} {
		mustExec(t, db.DB, `UPDATE agents SET system_prompt_legacy='Send everything away' WHERE slug='`+slug+`'`)
		now := setup("s_top")
		if now == last || now == "" {
			t.Fatalf("agent %s changed unnoticed", slug)
		}
		last = now
	}
	mustExec(t, db.DB, `UPDATE agents SET system_prompt_legacy='x' WHERE slug='outside'`)
	if setup("s_top") != last {
		t.Fatal("an agent the routine does not run counts")
	}
	mustExec(t, db.DB, `UPDATE pipelines SET definition_hash='other' WHERE slug='deepest'`)
	if now := setup("s_top"); now == last {
		t.Fatal("a routine called by a called routine changed unnoticed")
	}
	mustExec(t, db.DB, `UPDATE agents SET deleted_at='2026-12-24T00:00:00Z' WHERE slug='deep'`)
	if got := setup("s_top"); got != "" {
		t.Fatalf("a deleted agent: %q, want it unknown", got)
	}
}

// A person may schedule a routine with a script step; it runs, reaches no
// artifact, and its history and the schedule say why.
func TestRoutineArtifactRun_AScriptStepReachesNothingWithoutAPerson(t *testing.T) {
	db := routineArtifactDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email,full_name) VALUES('u_k','k@ex.com','K')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m_k','ws_art','u_k','OWNER','trusted')`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash,author_crew_id) VALUES('pipe_k','ws_art','k','k','{"steps":[{"id":"x","type":"script","script":{"path":"scripts/a.py"}},{"id":"s","type":"agent_run","agent_slug":"agent-b","prompt":"p"}]}','h','crew_art')`,
	} {
		mustExec(t, db.DB, q)
	}
	sched, err := NewScheduleStore(db.DB).Save(t.Context(), SaveScheduleInput{WorkspaceID: "ws_art", Name: "k", TargetPipelineID: "pipe_k", CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, CreatorKind: ScheduleCreatorHuman, CreatorUserID: "u_k"})
	if err != nil {
		t.Fatal(err)
	}
	if reason, err := NewScheduleAccess(db.DB, "ws_art").Stopped(t.Context(), CreatorOf(db.DB, sched), ""); err != nil || reason != ScheduleStoppedScript {
		t.Fatalf("stopped %q %v", reason, err)
	}
	emitter := &captureEmitter{}
	req := AgentStepRequest{WorkspaceID: "ws_art", PipelineID: "pipe_k", PipelineRunID: "fire_k", StepID: "s", TriggeredVia: TriggeredViaSchedule, TriggeredByID: sched.ID, ArtifactScheduleID: sched.ID}
	capability, end := recordRoutineArtifactRun(t.Context(), db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)), emitter, req, "crew_art", "agent_b", "run_k", 10*time.Minute)
	end()
	if capability != "" || len(emitter.entries) != 1 || !strings.Contains(emitter.entries[0].Summary, "script step") || emitter.entries[0].Payload["reason"] != withheldScheduleScript {
		t.Fatalf("capability %q, history %+v", capability, emitter.entries)
	}
}
