package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

type failingPreflight struct{ check func() error }

func (f failingPreflight) Check(context.Context, PreflightRequest) error { return f.check() }

func TestOnlyABusyDatabaseIsWorthAnotherTry(t *testing.T) {
	open := func(path string) *sql.DB {
		db, err := sql.Open("sqlite", path+"?_txlock=immediate&_pragma=busy_timeout(0)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	path := filepath.Join(t.TempDir(), "x.db")
	holder, other := open(path), open(path)
	tx, err := holder.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	busy := NewRunStore(other).insertBeforeHooks(t.Context(), &RunRecord{ID: "r"}, &RunInput{}, func(*sql.Tx) error { return nil })
	_, broken := holder.ExecContext(t.Context(), `SELECT * FROM missing`)
	for name, c := range map[string]struct {
		err             error
		check, tryAgain bool
	}{
		"busy at the start of the run": {busy, true, true},
		"out of time":                  {NewStartCheckFailed(fmt.Errorf("read: %w", context.DeadlineExceeded)), true, true},
		"broken":                       {NewStartCheckFailed(broken), true, false},
		"cancelled":                    {NewStartCheckFailed(context.Canceled), false, false},
		"inside a run":                 {insideRun(fmt.Errorf("call: %w", busy)), false, false},
	} {
		var got *StartCheckFailed
		if errors.As(c.err, &got) != c.check || (got != nil && got.Temporary != c.tryAgain) {
			t.Errorf("%s: %#v", name, c.err)
		}
	}
}

// The database fails after every earlier check passed, in the transaction that
// writes the run. Nothing starts and the caller's key is free again.
func TestACheckThatFailsAtTheLastMomentStartsNothing(t *testing.T) {
	r := newPinningRig(t)
	seedPipelineDef(t, r.db, "pipe_risky", "risky", riskyRecipe)
	p, err := r.deps.Store.GetByID(t.Context(), "pipe_risky")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.deps.Store.ActivateReviewed(t.Context(), p, "user_reviewer"); err != nil {
		t.Fatal(err)
	}
	rename := func(from, to string) {
		if _, err := r.db.Exec(`ALTER TABLE ` + from + ` RENAME TO ` + to); err != nil {
			t.Fatal(err)
		}
	}
	first := true
	r.scheduler.executor.WithRunPreflight(failingPreflight{func() error {
		if first {
			first = false
			rename("routine_version_approvals", "away")
		}
		return nil
	}})
	in := RunInput{PipelineID: "pipe_risky", WorkspaceID: "ws_test", Mode: ModeRun, IdempotencyKey: "once"}
	res, err := r.scheduler.executor.Run(t.Context(), in)
	var failed *StartCheckFailed
	if !errors.As(err, &failed) || failed.Temporary || (res != nil && res.RunID != "") {
		t.Fatalf("%+v %v", res, err)
	}
	var runs int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs`).Scan(&runs); err != nil || runs != 0 {
		t.Fatalf("%d runs (%v)", runs, err)
	}
	rename("away", "routine_version_approvals")
	if res, err = r.scheduler.executor.Run(t.Context(), in); err != nil || res.Status != "COMPLETED" {
		t.Errorf("the same key again: %+v %v", res, err)
	}
}

func TestAScheduleOutlivesAFailedStartCheck(t *testing.T) {
	r := newCircuitBreakerRig(t)
	seedPipelineDef(t, r.db, "pipe_main", "main", pinV1DSL)
	sched := r.saveScheduleWithMax(t, "pipe_main", 2)
	var failure error
	r.scheduler.executor.WithRunPreflight(failingPreflight{func() error { return failure }})
	fire := func(day int) *Schedule {
		t.Helper()
		row, err := r.store.GetByID(t.Context(), sched.ID)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 1, day, 8, 0, 0, 0, time.UTC)
		row.NextRunAt = &at
		r.scheduler.fireOne(t.Context(), row)
		if row, err = r.store.GetByID(t.Context(), sched.ID); err != nil {
			t.Fatal(err)
		}
		return row
	}
	failure = NewStartCheckFailed(context.DeadlineExceeded)
	for try := range scheduleCheckRetries {
		if row := fire(1); row.LastStatus != "" || row.LastRunAt != nil {
			t.Fatalf("try %d: %+v", try, row)
		}
	}
	if n := countInboxAlerts(t, r, "failed_run"); n != 0 {
		t.Errorf("%d cards while trying again", n)
	}
	if row := fire(1); row.LastStatus != ScheduleCheckFailed {
		t.Fatalf("after the last try: %+v", row)
	}
	failure = NewStartCheckFailed(errors.New("no such table"))
	for day := 2; day <= 4; day++ {
		if row := fire(day); !row.Enabled || row.ConsecutiveFailures != 0 || row.LastStatus != ScheduleCheckFailed {
			t.Fatalf("day %d: %+v", day, row)
		}
	}
	if n := countInboxAlerts(t, r, "failed_run"); n != 1 {
		t.Errorf("%d cards for one trouble, want 1", n)
	}
	failure = nil
	if row := fire(5); row.LastStatus != "COMPLETED" {
		t.Errorf("afterwards: %+v", row)
	}
}

func TestAQueuedStartIsCheckedAgainALimitedNumberOfTimes(t *testing.T) {
	for name, c := range map[string]struct {
		err      error
		attempts int
		status   string
		says     string
	}{
		"busy":      {NewStartCheckFailed(context.DeadlineExceeded), 0, "pending", "retried"},
		"busy long": {NewStartCheckFailed(context.DeadlineExceeded), maxPendingAttemptsWithoutTTL - 1, "failed", "too busy"},
		"broken":    {NewStartCheckFailed(errors.New("no such table")), 0, "failed", "could not check"},
	} {
		waiting := enqueueDue(t, 1)
		if _, err := waiting.db.ExecContext(t.Context(), `UPDATE pending_runs SET dispatch_attempts=? WHERE id='pa'`, c.attempts); err != nil {
			t.Fatal(err)
		}
		NewPendingRunDispatcher(waiting, rejectedPendingExecutor{c.err}, nil).fireOne(t.Context(), PendingRun{ID: "pa"})
		if pr, err := waiting.Get(t.Context(), "w", "pa"); err != nil || pr.Status != c.status || !strings.Contains(pr.LastError, c.says) {
			t.Errorf("%s: %+v (%v)", name, pr, err)
		}
	}
}

// wakeRig is a schedule with a probe and the real deduplication. fail decides,
// for the routine about to start, whether its start can be checked.
func wakeRig(t *testing.T, probe string, failClosed bool) (r *pinningRig, fail map[string]error, fire func(day int) *Schedule, runs func(pipeline string) int) {
	r = newPinningRig(t)
	seedPipelineDef(t, r.db, "pipe_main", "main", transformPipelineDef("main", "ran"))
	seedPipelineDef(t, r.db, "pipe_probe", "probe", probe)
	sched, err := r.store.Save(t.Context(), SaveScheduleInput{WorkspaceID: "ws_test", Name: "gated", TargetPipelineID: "pipe_main", WakePipelineID: "pipe_probe",
		WakeFailClosed: failClosed, CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, MaxConsecutiveFailures: 2})
	if err != nil {
		t.Fatal(err)
	}
	fail = map[string]error{}
	r.scheduler.executor.WithRunPreflight(preflightErr(func(req PreflightRequest) error { return fail[req.PipelineID] }))
	fire = func(day int) *Schedule {
		t.Helper()
		if _, err := r.db.Exec(`UPDATE pipeline_schedules SET next_run_at=?`, tsformat.Format(time.Date(2026, 1, day, 8, 0, 0, 0, time.UTC))); err != nil {
			t.Fatal(err)
		}
		row, err := r.store.GetByID(t.Context(), sched.ID)
		if err != nil {
			t.Fatal(err)
		}
		r.scheduler.fireOne(t.Context(), row)
		if row, err = r.store.GetByID(t.Context(), sched.ID); err != nil {
			t.Fatal(err)
		}
		return row
	}
	runs = func(pipeline string) (n int) {
		t.Helper()
		if err := r.db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE pipeline_id=?`, pipeline).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	return r, fail, fire, runs
}

type preflightErr func(PreflightRequest) error

func (f preflightErr) Check(_ context.Context, req PreflightRequest) error { return f(req) }

// The probe said yes and the main run could not be checked: the next tick
// starts it, once, on the same answer and without another probe.
func TestAWokenRunIsNotLostToAFailedCheck(t *testing.T) {
	busy := NewStartCheckFailed(context.DeadlineExceeded)
	broken := `{"dsl_version":"1.0","name":"probe","steps":[{"id":"t","type":"transform","transform":{"input":"x","expression":".a.b"}}]}`
	for name, c := range map[string]struct {
		probe      string
		failClosed bool
		main       int
		wake       string
	}{
		"woke":                       {transformPipelineDef("probe", "yes"), false, 1, WakeStatusWoke},
		"the probe failed, open":     {broken, false, 1, WakeStatusError},
		"the probe failed, closed":   {broken, true, 0, WakeStatusHeld},
		"the probe said not to wake": {transformPipelineDef("probe", "false"), false, 0, WakeStatusSkipped},
	} {
		t.Run(name, func(t *testing.T) {
			r, fail, fire, runs := wakeRig(t, c.probe, c.failClosed)
			fail["pipe_main"] = busy
			before := fire(1)
			if c.main == 1 && (before.LastStatus != "" || runs("pipe_main") != 0) {
				t.Fatalf("while busy: %+v", before)
			}
			delete(fail, "pipe_main")
			row := fire(1)
			if runs("pipe_main") != c.main || runs("pipe_probe") != 1 || row.WakeCheckCount-(1-c.main) != 1 || row.LastWakeStatus != c.wake && c.main == 1 {
				t.Errorf("%d main runs, %d probes, %+v", runs("pipe_main"), runs("pipe_probe"), row)
			}
			if c.main == 1 && row.LastStatus != "COMPLETED" {
				t.Errorf("main run: %+v", row)
			}
			// Another tick for the same occurrence starts nothing more.
			if fire(1); runs("pipe_main") != c.main || runs("pipe_probe") != 1 {
				t.Errorf("again: %d main runs, %d probes", runs("pipe_main"), runs("pipe_probe"))
			}
			if n := countInboxAlerts(t, r, "failed_run"); n != 0 {
				t.Errorf("%d cards", n)
			}
		})
	}
}

// A probe or a main run that nobody can check starts nothing, whatever the
// probe's policy, and is said aloud once the tries are over.
func TestAGatedScheduleSaysThatItCannotBeChecked(t *testing.T) {
	for _, which := range []string{"pipe_main", "pipe_probe"} {
		for _, failClosed := range []bool{false, true} {
			t.Run(fmt.Sprint(which, failClosed), func(t *testing.T) {
				r, fail, fire, runs := wakeRig(t, transformPipelineDef("probe", "yes"), failClosed)
				fail[which] = NewStartCheckFailed(context.DeadlineExceeded)
				for try := range scheduleCheckRetries {
					if row := fire(1); row.LastStatus != "" || runs("pipe_main") != 0 {
						t.Fatalf("try %d: %d runs, %+v", try, runs("pipe_main"), row)
					}
				}
				// Tries belong to one occurrence: another one has all of its own.
				for try := range scheduleCheckRetries {
					if row := fire(2); row.LastStatus != "" {
						t.Fatalf("next occurrence, try %d: %+v", try, row)
					}
				}
				if row := fire(2); row.LastStatus != ScheduleCheckFailed || row.ConsecutiveFailures != 0 || !row.Enabled || runs("pipe_main") != 0 {
					t.Errorf("after the last try: %d runs, %+v", runs("pipe_main"), row)
				}
				if n := countInboxAlerts(t, r, "failed_run"); n != 1 {
					t.Errorf("%d cards", n)
				}
			})
		}
	}
}

// A probe that is still deciding lets nothing start.
func TestAProbeWithoutAResultDecidesNothing(t *testing.T) {
	r, fail, fire, runs := wakeRig(t, transformPipelineDef("probe", "yes"), false)
	fail["pipe_main"] = NewStartCheckFailed(context.DeadlineExceeded)
	fire(1)
	for _, status := range []string{"running", "waiting", "queued"} {
		if _, err := r.db.Exec(`UPDATE pipeline_runs SET status=? WHERE pipeline_id='pipe_probe'`, status); err != nil {
			t.Fatal(err)
		}
		delete(fail, "pipe_main")
		if fire(1); runs("pipe_main") != 0 {
			t.Fatalf("%s: the main run started", status)
		}
	}
}

// The probe's answer holds for the schedule and the probe it was asked for. After
// a change of either the occurrence is skipped: the main run was not agreed to,
// and the probe is not run twice.
func TestAWakeAnswerIsNotUsedForAnotherSetup(t *testing.T) {
	edit := func(change func(*SaveScheduleInput)) func(*testing.T, *pinningRig, *Schedule) {
		return func(t *testing.T, r *pinningRig, row *Schedule) {
			in := SaveScheduleInput{ID: row.ID, WorkspaceID: "ws_test", Name: "gated", TargetPipelineID: "pipe_main", WakePipelineID: "pipe_probe", Inputs: map[string]any{},
				CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true}
			change(&in)
			if _, err := r.store.SaveValidated(t.Context(), in); err != nil {
				t.Fatal(err)
			}
		}
	}
	one := 1
	for name, c := range map[string]struct {
		change func(*testing.T, *pinningRig, *Schedule)
		runs   int
	}{
		"nothing that matters":    {edit(func(in *SaveScheduleInput) { in.Name = "renamed" }), 1},
		"what the probe is asked": {edit(func(in *SaveScheduleInput) { in.WakeInputs = map[string]any{"of": "another"} }), 0},
		"what runs":               {edit(func(in *SaveScheduleInput) { in.TargetPipelineID = "pipe_other" }), 0},
		"its version":             {edit(func(in *SaveScheduleInput) { in.TargetPipelineVersion = &one }), 0},
		"its inputs":              {edit(func(in *SaveScheduleInput) { in.Inputs = map[string]any{"of": "another"} }), 0},
		"the policy":              {edit(func(in *SaveScheduleInput) { in.WakeFailClosed = true }), 0},
		// Another routine was not asked yet, so it is: one run of it and one main run.
		"another probe": {edit(func(in *SaveScheduleInput) { in.WakePipelineID = "pipe_other" }), 2},
		"the probe's version": {func(t *testing.T, r *pinningRig, _ *Schedule) {
			if _, err := r.db.Exec(`UPDATE pipelines SET definition_hash='newer' WHERE id='pipe_probe'`); err != nil {
				t.Fatal(err)
			}
		}, 0},
		"the probe is gone": {func(t *testing.T, r *pinningRig, _ *Schedule) {
			if _, err := r.db.Exec(`UPDATE pipelines SET deleted_at='2026-01-01T00:00:00Z' WHERE id='pipe_probe'`); err != nil {
				t.Fatal(err)
			}
		}, -1},
	} {
		t.Run(name, func(t *testing.T) {
			r, fail, fire, runs := wakeRig(t, transformPipelineDef("probe", "yes"), false)
			seedPipelineDef(t, r.db, "pipe_other", "other", transformPipelineDef("other", "ran"))
			if _, err := r.db.Exec(`INSERT INTO pipeline_versions(id,pipeline_id,version,definition_json,definition_hash,author_type,author_id) SELECT 'v1',id,1,definition_json,definition_hash,'user','u' FROM pipelines WHERE id='pipe_main'`); err != nil {
				t.Fatal(err)
			}
			fail["pipe_main"] = NewStartCheckFailed(context.DeadlineExceeded)
			row := fire(1)
			c.change(t, r, row)
			due, err := r.store.GetByID(t.Context(), row.ID)
			if err != nil || !due.NextRunAt.Equal(time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)) {
				t.Fatalf("the occurrence is not due any more: %+v %v", due, err)
			}
			delete(fail, "pipe_main")
			row = fire(1)
			if c.runs < 0 { // The probe cannot be asked at all, which its own policy decides.
				c.runs = 1
			}
			if n := runs("pipe_main") + runs("pipe_other"); n != c.runs || runs("pipe_probe") != 1 || !row.NextRunAt.After(time.Now()) {
				t.Errorf("%d main runs, %d probes, %+v", n, runs("pipe_probe"), row)
			}
		})
	}
}

// A probe that waits for a person starts nothing under either policy, on the
// tick that asked it, on a repeated one, and after the person answered.
func TestAWaitingProbeStartsNothing(t *testing.T) {
	probe := `{"dsl_version":"1.0","name":"probe","steps":[{"id":"ask","type":"wait","wait":{"kind":"approval","approval_prompt":"Wake?"}},{"id":"t","type":"transform","needs":["ask"],"transform":{"input":"yes","expression":"."}}]}`
	for _, failClosed := range []bool{false, true} {
		t.Run(fmt.Sprint(failClosed), func(t *testing.T) {
			r, _, fire, runs := wakeRig(t, probe, failClosed)
			row := fire(1)
			var status string
			if err := r.db.QueryRow(`SELECT status FROM pipeline_runs WHERE pipeline_id='pipe_probe'`).Scan(&status); err != nil || status != "waiting" {
				t.Fatalf("the probe is %q (%v)", status, err)
			}
			if runs("pipe_main") != 0 || row.LastWakeStatus != WakeStatusSkipped || !row.NextRunAt.After(time.Now()) {
				t.Fatalf("waiting: %d main runs, %+v", runs("pipe_main"), row)
			}
			if fire(1); runs("pipe_main") != 0 {
				t.Fatal("a repeated tick started the main run")
			}
			if _, err := r.db.Exec(`UPDATE pipeline_runs SET status='completed', output='yes' WHERE pipeline_id='pipe_probe'`); err != nil {
				t.Fatal(err)
			}
			due, err := r.store.listDueSchedules(t.Context())
			if err != nil || len(due) != 0 {
				t.Fatalf("due after the answer: %d %v", len(due), err)
			}
		})
	}
}

// A restart between the probe and the main run changes nothing about the answer.
func TestAWakeAnswerOutlivesARestart(t *testing.T) {
	r, fail, fire, runs := wakeRig(t, transformPipelineDef("probe", "yes"), false)
	fail["pipe_main"] = NewStartCheckFailed(context.DeadlineExceeded)
	fire(1)
	r.deps.RunStore = NewRunStore(r.db)
	exec := NewWiredExecutor(r.deps)
	r.store = NewScheduleStore(r.db)
	r.scheduler = NewPipelineScheduler(r.store, r.deps.Store, exec, slog.New(slog.DiscardHandler))
	if row := fire(1); runs("pipe_main") != 1 || runs("pipe_probe") != 1 || row.LastStatus != "COMPLETED" {
		t.Errorf("%d main runs, %d probes, %+v", runs("pipe_main"), runs("pipe_probe"), row)
	}
	if fire(1); runs("pipe_main") != 1 {
		t.Errorf("%d main runs", runs("pipe_main"))
	}
}

// An agent's save that pins a strict schedule between the wake check and the
// main run changes what the answer was given for.
func TestAPinByAnAgentsSaveEndsAWakeAnswer(t *testing.T) {
	r, fail, fire, runs := wakeRig(t, transformPipelineDef("probe", "yes"), false)
	for _, q := range []string{`ALTER TABLE crews ADD COLUMN autonomy_level TEXT`, `INSERT INTO crews(id,workspace_id,autonomy_level) VALUES('crew_strict','ws_test','strict')`, `UPDATE pipelines SET author_crew_id='crew_strict' WHERE id='pipe_main'`,
		`INSERT INTO pipeline_versions(id,pipeline_id,version,definition_json,definition_hash,author_type,author_id) SELECT 'v1',id,1,definition_json,definition_hash,'user','u' FROM pipelines WHERE id='pipe_main'`} {
		if _, err := r.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	fail["pipe_main"] = NewStartCheckFailed(context.DeadlineExceeded)
	fire(1)
	crew, now := "crew_strict", time.Now().UTC()
	agent := &ScheduleAgent{Crew: crew, Caller: crew}
	if _, err := r.deps.Store.Save(t.Context(), SaveInput{WorkspaceID: "ws_test", Slug: "main", Name: "main", DefinitionJSON: transformPipelineDef("main", "newer"), OwnerCrewID: &crew,
		Author: AuthorMeta{CrewID: crew, Via: AuthoredViaAgent}, LastTestRunAt: &now, LastTestRunPassed: true, Agent: agent}); err != nil {
		t.Fatal(err)
	}
	if agent.Pinned == nil || agent.Pinned.Version != 1 {
		t.Fatalf("the save pinned %+v", agent.Pinned)
	}
	delete(fail, "pipe_main")
	if row := fire(1); runs("pipe_main") != 0 || runs("pipe_probe") != 1 || row.LastWakeStatus != WakeStatusSkipped || !row.NextRunAt.After(time.Now()) {
		t.Errorf("%d main runs, %d probes, %+v", runs("pipe_main"), runs("pipe_probe"), row)
	}
}
