package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// installApprovalSchema adds the real approvals table and what a decision and
// a crew's integrations read and write beside it.
func installApprovalSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	files, err := filepath.Glob("../database/migrations/*_routine_version_approvals.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("approvals migration: %v %v", files, err)
	}
	body, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(body) + `
CREATE TABLE IF NOT EXISTS audit_logs (id TEXT PRIMARY KEY, workspace_id TEXT, user_id TEXT, action TEXT, entity_type TEXT, entity_id TEXT, metadata TEXT, created_at TEXT);
CREATE TABLE IF NOT EXISTS composio_settings (workspace_id TEXT PRIMARY KEY, encrypted_api_key TEXT NOT NULL, label TEXT, default_user_id TEXT, default_mcp_server_id TEXT);
CREATE TABLE IF NOT EXISTS workspace_mcp_servers (id TEXT PRIMARY KEY, workspace_id TEXT, name TEXT, display_name TEXT, icon TEXT, enabled INTEGER, deleted_at TEXT);
CREATE TABLE IF NOT EXISTS agent_mcp_bindings (id TEXT PRIMARY KEY, agent_id TEXT, mcp_server_id TEXT, mcp_server_scope TEXT, credential_id TEXT, enabled INTEGER);`); err != nil {
		t.Fatalf("approvals schema: %v", err)
	}
}

const riskyRecipe = `{"dsl_version":"1.0","name":"r","egress_targets":["a.example.com"],"steps":[{"id":"t","type":"agent_run","agent_slug":"agent_lead","prompt":"say it"}]}`

func approvalRig(t *testing.T) (*sql.DB, *Store, *Pipeline) {
	t.Helper()
	db := openResumeTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	store := NewStore(db)
	return db, store, saveResumePipeline(t, store, "r", riskyRecipe)
}

// A run that waits for a person goes on with the version it started with, and
// only while that version is approved and the routine may run.
func TestAWaitingRunGoesOnOnlyWithAnApprovedVersion(t *testing.T) {
	risky := strings.Replace(asyncApprovalDAGDSL, `"steps"`, `"egress_targets":["a.example.com"],"steps"`, 1)
	for name, c := range map[string]struct {
		change string
		want   RunStatus
		says   string
	}{
		"approved":            {"", RunStatusCompleted, ""},
		"approval gone":       {`DELETE FROM routine_version_approvals`, RunStatusInterrupted, "needs approval"},
		"another crew":        {`UPDATE pipelines SET author_crew_id='crew_b'`, RunStatusInterrupted, "needs approval"},
		"disabled":            {`UPDATE pipelines SET status='disabled'`, RunStatusInterrupted, "status=disabled"},
		"a new host added":    {`UPDATE pipeline_runs SET executed_definition_json=json_insert(executed_definition_json,'$.egress_targets[#]','b.example.com')`, RunStatusInterrupted, "changed step"},
		"no longer a version": {`DELETE FROM pipeline_versions WHERE version=1`, RunStatusInterrupted, "needs approval"},
	} {
		t.Run(name, func(t *testing.T) {
			db := openResumeTestDB(t)
			t.Cleanup(func() { db.Close() })
			installExecutionSchema(t, db)
			store, runs, waits := NewStore(db), NewRunStore(db), NewSQLWaitpointStore(db)
			t.Cleanup(waits.Close)
			p := saveResumePipeline(t, store, "waits", risky)
			exec := NewExecutor(store, NewResolver(db), newMockRunner(), &captureEmitter{}).
				WithRunStore(runs).WithExecutionStore(NewExecutionStore(db)).WithWaitpointStore(waits).WithRunRegistry(NewRunRegistry())
			started, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
			if err != nil || started.Status != "WAITING" {
				t.Fatalf("start: %+v %v", started, err)
			}
			saveResumePipeline(t, store, "waits", strings.ReplaceAll(asyncApprovalDAGDSL, "final-", "other-"))
			if c.change != "" {
				if _, err := db.Exec(c.change); err != nil {
					t.Fatal(err)
				}
			}
			if err := waits.CompleteApproval(t.Context(), "ws_test", started.WaitpointToken, true, "user", ""); err != nil {
				t.Fatal(err)
			}
			exec.ResumeAfterApproval(started.RunID, nil)
			got := waitForRunStatus(t, runs, started.RunID, c.want, 5*time.Second)
			if (c.want == RunStatusCompleted) != (got.Output == "final-drafted") || !strings.Contains(got.ErrorMessage, c.says) {
				t.Errorf("output %q, reason %q", got.Output, got.ErrorMessage)
			}
		})
	}
}

// The same content can be kept once per authority. A waiting run goes on with
// the version it started with, so only the approval of that one counts.
func TestAWaitingRunAsksForItsOwnVersionOfARepeatedContent(t *testing.T) {
	risky := strings.Replace(asyncApprovalDAGDSL, `"steps"`, `"egress_targets":["a.example.com"],"steps"`, 1)
	for approved, want := range map[int]RunStatus{1: RunStatusCompleted, 2: RunStatusInterrupted} {
		db := openResumeTestDB(t)
		t.Cleanup(func() { db.Close() })
		installExecutionSchema(t, db)
		store, runs, waits := NewStore(db), NewRunStore(db), NewSQLWaitpointStore(db)
		t.Cleanup(waits.Close)
		p := saveResumePipeline(t, store, "waits", risky)
		exec := NewExecutor(store, NewResolver(db), newMockRunner(), &captureEmitter{}).
			WithRunStore(runs).WithExecutionStore(NewExecutionStore(db)).WithWaitpointStore(waits).WithRunRegistry(NewRunRegistry())
		pin := 1
		started, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun, PinnedVersion: &pin})
		if err != nil || started.Status != "WAITING" {
			t.Fatalf("start: %+v %v", started, err)
		}
		repeatUnderAnotherAuthority(t, db, p.ID)
		if _, err := db.Exec(`UPDATE routine_version_approvals SET version=?`, approved); err != nil {
			t.Fatal(err)
		}
		if err := checkVersion(t.Context(), db, versionChoice{workspace: "ws_test", id: p.ID}); (err == nil) != (approved == 2) {
			t.Errorf("the live version with version %d approved: %v", approved, err)
		}
		for version := 1; version <= 2; version++ {
			if err := store.CheckVersionApproved(t.Context(), "ws_test", p.ID, version); (err == nil) != (version == approved) {
				t.Errorf("version %d with version %d approved: %v", version, approved, err)
			}
		}
		if err := waits.CompleteApproval(t.Context(), "ws_test", started.WaitpointToken, true, "user", ""); err != nil {
			t.Fatal(err)
		}
		exec.ResumeAfterApproval(started.RunID, nil)
		if got := waitForRunStatus(t, runs, started.RunID, want, 5*time.Second); (want == RunStatusInterrupted) != strings.Contains(got.ErrorMessage, "needs approval") {
			t.Errorf("version %d approved: reason %q", approved, got.ErrorMessage)
		}
	}
}

// repeatUnderAnotherAuthority keeps the content of version 1 once more as
// version 2, under another authority, and makes that one live.
func repeatUnderAnotherAuthority(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	other := strings.Repeat("b", 64)
	if _, err := db.Exec(`INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id, authority_fingerprint)
		SELECT 'v_other', pipeline_id, 2, definition_json, definition_hash, 'user', 'u', ? FROM pipeline_versions WHERE pipeline_id=? AND version=1`, other, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE pipelines SET head_version=2, publication_authority_fingerprint=? WHERE id=?`, other, id); err != nil {
		t.Fatal(err)
	}
}

// The live version is the one with the live authority, whatever its number.
func TestApprovingTheLiveVersionPicksItsAuthority(t *testing.T) {
	db, store, p := approvalRig(t)
	repeatUnderAnotherAuthority(t, db, p.ID)
	for _, want := range []int{2, 1} {
		if want == 1 {
			if _, err := db.Exec(`UPDATE pipelines SET publication_authority_fingerprint='legacy-trusted:v1' WHERE id=?`, p.ID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`DELETE FROM routine_version_approvals`); err != nil {
			t.Fatal(err)
		}
		if err := store.ActivateReviewed(t.Context(), p, "user_reviewer"); err != nil {
			t.Fatal(err)
		}
		var got int
		if err := db.QueryRow(`SELECT version FROM routine_version_approvals`).Scan(&got); err != nil || got != want {
			t.Errorf("approved version %d (%v), want %d", got, err, want)
		}
	}
}

// A schedule whose version waits for an approval stays on, says so, and runs
// again once somebody approves it.
func TestAScheduleOutlivesAMissingApproval(t *testing.T) {
	r := newCircuitBreakerRig(t)
	seedKeptRoutine(t, r.db, "pipe_risky", "risky", riskyRecipe)
	sched := r.saveScheduleWithMax(t, "pipe_risky", 2)
	if _, err := r.db.Exec(`DELETE FROM routine_version_approvals`); err != nil {
		t.Fatal(err)
	}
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
	for day := 1; day <= 4; day++ {
		if row := fire(day); !row.Enabled || row.ConsecutiveFailures != 0 || row.LastStatus != ScheduleNeedsApproval {
			t.Fatalf("day %d: %+v", day, row)
		}
	}
	card := approvalCards(t, r.db)
	if len(card) != 1 || countInboxAlerts(t, r, "failed_run") != 0 {
		t.Fatalf("cards for one missing approval: %q", card)
	}
	for _, want := range []string{"did not start `risky`", "version 1 of `risky` needs approval", "crewship routine approve risky --version 1", "This occurrence is not repeated"} {
		if !strings.Contains(card[0], want) {
			t.Errorf("the card does not say %q: %s", want, card[0])
		}
	}
	p, err := r.deps.Store.GetByID(t.Context(), "pipe_risky")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.deps.Store.ActivateReviewed(t.Context(), p, "user_reviewer"); err != nil {
		t.Fatal(err)
	}
	if row := fire(5); !row.Enabled || row.LastStatus != "COMPLETED" {
		t.Errorf("after the approval: %+v", row)
	}
}

func approvalCards(t *testing.T, db *sql.DB) (out []string) {
	t.Helper()
	rows, err := db.Query(`SELECT title || char(10) || body_md FROM inbox_items WHERE kind='escalation' AND state != 'resolved' AND source_id LIKE 'routine_approval:%' ORDER BY source_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

const callsDSL = `{"dsl_version":"1.0","name":"calls","steps":[{"id":"first","type":"transform","transform":{"input":"{\"a\":1}","expression":"."}},{"id":"call","type":"call_pipeline","pipeline_slug":"%s"}]}`

// A scheduled run that fails because a routine it calls waits for an approval
// stays a failed run, but does not switch its schedule off. Any other failure
// of the called routine still does.
func TestAScheduleOutlivesAMissingApprovalOfACalledRoutine(t *testing.T) {
	for _, chain := range [][]string{{"parent", "child"}, {"parent", "middle", "child"}} {
		r := newCircuitBreakerRig(t)
		seedKeptRoutine(t, r.db, "pipe_child", "child", riskyRecipe)
		for i, slug := range chain[:len(chain)-1] {
			seedKeptRoutine(t, r.db, "pipe_"+slug, slug, fmt.Sprintf(callsDSL, chain[i+1]))
		}
		sched := r.saveScheduleWithMax(t, "pipe_parent", 2)
		if _, err := r.db.Exec(`DELETE FROM routine_version_approvals`); err != nil {
			t.Fatal(err)
		}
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
		runs := func() (n int) {
			t.Helper()
			if err := r.db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE pipeline_id='pipe_parent'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		for day := 1; day <= 4; day++ {
			row := fire(day)
			if !row.Enabled || row.ConsecutiveFailures != 0 || row.LastStatus != ScheduleNeedsApproval || row.LastRunID == "" || runs() != day {
				t.Fatalf("%v, day %d: %d runs, %+v", chain, day, runs(), row)
			}
			var status, reason, outputs string
			if err := r.db.QueryRow(`SELECT status, error_message, COALESCE((SELECT group_concat(step_id) FROM pipeline_run_step_outputs o WHERE o.run_id=r.id), '') FROM pipeline_runs r WHERE id=?`, row.LastRunID).Scan(&status, &reason, &outputs); err != nil {
				t.Fatal(err)
			}
			if status != "failed" || !strings.Contains(reason, `"child"`) || !strings.Contains(reason, "needs approval") || outputs != "first" {
				t.Errorf("%v: run %s, %q, outputs %s", chain, status, reason, outputs)
			}
		}
		card := approvalCards(t, r.db)
		if len(card) != 1 || !strings.Contains(card[0], "ran `parent` and the run failed where it calls `child`: version 1 of `child` needs approval") || !strings.Contains(card[0], "may already have done their work") {
			t.Errorf("%v: cards %q", chain, card)
		}
		if _, err := r.db.Exec(`INSERT INTO routine_version_approvals (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
			SELECT id, workspace_id, head_version, definition_hash, COALESCE(author_crew_id,''), 'approved', 'user_reviewer', '2026-01-01' FROM pipelines WHERE slug='child'`); err != nil {
			t.Fatal(err)
		}
		if runs() != 4 {
			t.Errorf("%v: an approval started a run", chain)
		}
		if row := fire(5); row.LastStatus != "COMPLETED" {
			t.Errorf("%v after the approval: %+v", chain, row)
		}
		if _, err := r.db.Exec(`UPDATE pipelines SET definition_json=? WHERE slug='child'`, failingTransformDSL); err != nil {
			t.Fatal(err)
		}
		if row := fire(6); row.LastStatus != "FAILED" || row.ConsecutiveFailures != 1 {
			t.Errorf("%v, the called routine fails by itself: %+v", chain, row)
		}
		if row := fire(7); row.Enabled || row.DisabledReason != scheduleDisabledReasonCircuitBreaker {
			t.Errorf("%v, the called routine fails again: %+v", chain, row)
		}
	}
}

// seedKeptRoutine is seedPipelineDef with its version kept, as a save leaves it.
func seedKeptRoutine(t *testing.T, db *sql.DB, id, slug, definition string) {
	t.Helper()
	seedPipelineDef(t, db, id, slug, definition)
	if _, err := db.Exec(`INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id, created_at)
		SELECT 'v_'||id, id, head_version, definition_json, definition_hash, 'user', 'u', '2026-01-01' FROM pipelines WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
}

// What an approval is bound to. Each change makes it count for nothing.
func TestAnApprovalNamesOneVersionOfOneRoutine(t *testing.T) {
	for name, change := range map[string]string{
		"workspace": `UPDATE routine_version_approvals SET workspace_id='ws_other'`,
		"routine":   `UPDATE routine_version_approvals SET pipeline_id='pln_other'`,
		"version":   `UPDATE routine_version_approvals SET version=2`,
		"content":   `UPDATE routine_version_approvals SET definition_hash='other'`,
		"crew":      `UPDATE pipelines SET author_crew_id='crew_b'`,
	} {
		db, store, p := approvalRig(t)
		if err := store.CheckVersionApproved(t.Context(), "ws_test", p.ID, 1); err != nil {
			t.Fatalf("approved: %v", err)
		}
		if _, err := db.Exec(change); err != nil {
			t.Fatal(err)
		}
		if err := store.CheckVersionApproved(t.Context(), "ws_test", p.ID, 1); !errors.Is(err, ErrVersionNotApproved) {
			t.Errorf("another %s: %v", name, err)
		}
	}
}

// The version that was live before approvals counts only while it is live.
func TestAVersionFromBeforeApprovalsCountsOnlyWhileItIsLive(t *testing.T) {
	db, store, p := approvalRig(t)
	if _, err := db.Exec(`UPDATE routine_version_approvals SET decision='before_approvals', approved_by=NULL`); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckVersionApproved(t.Context(), "ws_test", p.ID, 1); err != nil {
		t.Errorf("live: %v", err)
	}
	saveResumePipeline(t, store, "r", strings.Replace(riskyRecipe, "say it", "say more", 1))
	if err := store.CheckVersionApproved(t.Context(), "ws_test", p.ID, 1); !errors.Is(err, ErrVersionNotApproved) {
		t.Errorf("after the next save: %v", err)
	}
}

// What cannot be read or decided is refused, each with its own reason.
func TestWhatCannotBeDecidedIsRefused(t *testing.T) {
	needs := strings.Replace(riskyRecipe, `"egress_targets":["a.example.com"]`, `"integrations_required":["github"]`, 1)
	db, store, p := approvalRig(t)
	check := func(version int) error { return store.CheckVersionApproved(t.Context(), "ws_test", p.ID, version) }
	if err := check(7); !errors.Is(err, ErrPinnedVersionNotFound) {
		t.Errorf("a missing version: %v", err)
	}
	// An agent saved it live while its crew had the integration.
	if _, err := db.Exec(`ALTER TABLE agents ADD COLUMN deleted_at TEXT`); err != nil {
		t.Fatal(err)
	}
	in := validSaveInput("needs")
	in.DefinitionJSON, in.ApprovedBy = needs, ""
	if _, err := db.Exec(`INSERT INTO composio_settings VALUES('ws_test','k','','u','s')`); err != nil {
		t.Fatal(err)
	}
	q, err := store.Save(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CheckVersionApproved(t.Context(), "ws_test", q.ID, 1); err != nil {
		t.Errorf("the crew has the integration: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM composio_settings`); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckVersionApproved(t.Context(), "ws_test", q.ID, 1); !errors.Is(err, ErrVersionNotApproved) {
		t.Errorf("the integration is gone: %v", err)
	}
	if _, err := db.Exec(`UPDATE pipeline_versions SET definition_json='{' WHERE pipeline_id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := check(1); !errors.Is(err, ErrVersionUnreadable) {
		t.Errorf("an unreadable definition: %v", err)
	}
	for _, table := range []string{"composio_settings", "routine_version_approvals"} {
		if _, err := db.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatal(err)
		}
		if err := store.CheckVersionApproved(t.Context(), "ws_test", q.ID, 1); err == nil || !strings.Contains(err.Error(), "no such table") {
			t.Errorf("without %s: %v", table, err)
		}
	}
}

// The transaction that writes a run asks again, so a change that lands after
// the first question and before the write refuses the run and leaves no row.
// The other order, the change after the write, leaves the run alone.
func TestTheStartOfARunAsksInItsOwnTransaction(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, store *Store, p *Pipeline)
		want   error
	}{
		"disabled": {func(t *testing.T, store *Store, p *Pipeline) {
			if err := store.SetStatus(t.Context(), p.ID, "disabled"); err != nil {
				t.Fatal(err)
			}
		}, ErrRoutineNotActive},
		"approval withdrawn": {func(t *testing.T, store *Store, p *Pipeline) {
			if _, err := store.db.Exec(`DELETE FROM routine_version_approvals`); err != nil {
				t.Fatal(err)
			}
		}, ErrVersionNotApproved},
		"deleted": {func(t *testing.T, store *Store, p *Pipeline) {
			if err := store.SoftDelete(t.Context(), p.ID); err != nil {
				t.Fatal(err)
			}
		}, ErrVersionNotApproved},
		// The run keeps the version it chose, which stays approved.
		"saved again": {func(t *testing.T, store *Store, p *Pipeline) {
			saveResumePipeline(t, store, "r", strings.Replace(riskyRecipe, "say it", "say more", 1))
		}, nil},
		// Approved for the other crew too, so only the move refuses it.
		"moved to another crew": {func(t *testing.T, store *Store, p *Pipeline) { moveApproved(t, store.db, p.ID, "crew_b") }, ErrRoutineChanged},
		"disabled and enabled again": {func(t *testing.T, store *Store, p *Pipeline) {
			if err := store.SetStatus(t.Context(), p.ID, "disabled"); err != nil {
				t.Fatal(err)
			}
			seen := *p
			seen.Status = "disabled"
			if err := store.ActivateReviewed(t.Context(), &seen, "user_reviewer"); err != nil {
				t.Fatal(err)
			}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			db, store, p := approvalRig(t)
			runs := NewRunStore(db)
			dsl, err := Parse([]byte(p.DefinitionJSON))
			if err != nil {
				t.Fatal(err)
			}
			in := RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun, startPrepared: true, pipeline: p, dsl: dsl}
			exec := NewExecutor(store, NewResolver(db), newMockRunner(), &captureEmitter{}).WithRunStore(runs)
			start := func(id string) error {
				return exec.persistRunStart(t.Context(), in, id, p.ID, "r", nil, time.Now())
			}
			if err := exec.checkRunVersion(t.Context(), in, p, dsl); err != nil {
				t.Fatalf("the first question: %v", err)
			}
			if err := start("before"); err != nil {
				t.Fatalf("the run first: %v", err)
			}
			c.change(t, store, p)
			if err := start("after"); !errors.Is(err, c.want) {
				t.Errorf("the change first: %v, want %v", err, c.want)
			}
			for id, want := range map[string]bool{"before": true, "after": c.want == nil} {
				if _, err := runs.Get(t.Context(), id); (err == nil) != want {
					t.Errorf("run %s: %v, want a row: %v", id, err, want)
				}
			}
		})
	}
}

// moveApproved puts the routine into another crew with the same content, and
// approves every version there.
func moveApproved(t *testing.T, db *sql.DB, id, crew string) {
	t.Helper()
	for _, q := range []string{`UPDATE pipelines SET author_crew_id=?2 WHERE id=?1`,
		`INSERT OR IGNORE INTO routine_version_approvals SELECT pipeline_id, workspace_id, version, definition_hash, ?2, decision, approved_by, approved_at
			FROM routine_version_approvals WHERE pipeline_id=?1`} {
		if _, err := db.Exec(q, id, crew); err != nil {
			t.Fatal(err)
		}
	}
}

// A run goes on with the crew it read. Every question it asks notices that the
// routine is in another one, whether or not the routine needs a review.
func TestEveryQuestionOfARunNamesItsCrew(t *testing.T) {
	one := 1
	for _, recipe := range []string{riskyRecipe, strings.Replace(riskyRecipe, `"egress_targets":["a.example.com"],`, "", 1)} {
		db, store, _ := approvalRig(t)
		p := saveResumePipeline(t, store, "moves", recipe)
		dsl, err := Parse([]byte(p.DefinitionJSON))
		if err != nil {
			t.Fatal(err)
		}
		exec := NewExecutor(store, NewResolver(db), newMockRunner(), &captureEmitter{})
		ask := func(want error) {
			t.Helper()
			for name, in := range map[string]RunInput{
				"live": {}, "pinned": {PinnedVersion: &one},
				"resumed": {resume: true, resumeDefinitionJSON: p.DefinitionJSON, resumeDefinitionHash: p.DefinitionHash},
			} {
				in.Mode = ModeRun
				for _, effective := range []*DSL{nil, dsl} {
					if err := exec.checkRunVersion(t.Context(), in, p, effective); !errors.Is(err, want) {
						t.Errorf("%s: %v, want %v", name, err, want)
					}
				}
			}
		}
		ask(nil)
		moveApproved(t, db, p.ID, "crew_b")
		ask(ErrRoutineChanged)
	}
}

type preflightFn func(PreflightRequest)

func (f preflightFn) Check(_ context.Context, req PreflightRequest) error { f(req); return nil }

// The called routine moves after the call read it and before it runs.
func TestACalledRoutineThatMovesDoesNotRun(t *testing.T) {
	for _, moves := range []bool{false, true} {
		db, store, p := approvalRig(t)
		parent := saveResumePipeline(t, store, "caller", `{"dsl_version":"1.0","name":"caller","steps":[{"id":"c","type":"call_pipeline","pipeline_slug":"r"}]}`)
		runner := newMockRunner()
		exec := NewExecutor(store, NewResolver(db), runner, &captureEmitter{}).WithPipelineResolver(store).WithRunPreflight(preflightFn(func(req PreflightRequest) {
			if moves && req.PipelineID == p.ID {
				moveApproved(t, db, p.ID, "crew_b")
			}
		}))
		res, err := exec.Run(t.Context(), RunInput{PipelineID: parent.ID, WorkspaceID: "ws_test", Mode: ModeRun})
		if err != nil {
			t.Fatal(err)
		}
		if ran := len(runner.calls) > 0; ran == moves || strings.Contains(res.ErrorMessage, ErrRoutineChanged.Error()) != moves {
			t.Errorf("moves %v: agent ran %v, %s %s", moves, ran, res.Status, res.ErrorMessage)
		}
	}
}

// A move in the middle of a start is nobody's failure: the scheduled start and
// the waiting one stay due and run in the crew the routine has then.
func TestAStartThatMetAMoveIsTriedAgain(t *testing.T) {
	db, schedules, sched := newGoldenRig(t)
	goldenSeedAgentPipeline(t, db, "pipe_main", "main", "agent_lead")
	goldenInsertSchedule(t, db, goldenScheduleRow{ID: "psched_due", TargetPipelineID: "pipe_main", CronExpr: "0 0 1 1 *", NextRunAt: time.Now().UTC().Add(-2 * time.Second)})
	for _, crew := range []string{"crew_b", "crew_a"} {
		if _, err := db.Exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES (?1, ?2, ?1, ?1)`, crew, goldenScheduleWS); err != nil {
			t.Fatal(err)
		}
	}
	moveApproved(t, db, "pipe_main", "crew_a")
	starts := 0
	sched.executor.WithRunPreflight(preflightFn(func(PreflightRequest) {
		if starts++; starts == 1 {
			moveApproved(t, db, "pipe_main", "crew_b")
		}
	}))
	sched.tick(t.Context())
	row, err := schedules.GetByID(t.Context(), "psched_due")
	if err != nil || goldenRunCount(t, db, "pipe_main") != 0 || row.LastStatus == "FAILED" || row.ConsecutiveFailures != 0 {
		t.Fatalf("after the move: %d runs, %+v (%v)", goldenRunCount(t, db, "pipe_main"), row, err)
	}
	sched.tick(t.Context())
	if row, err = schedules.GetByID(t.Context(), "psched_due"); err != nil || starts != 2 || goldenRunCount(t, db, "pipe_main") != 1 || row.LastStatus != "COMPLETED" {
		t.Errorf("next tick: %d starts, %d runs, %+v (%v)", starts, goldenRunCount(t, db, "pipe_main"), row, err)
	}

	waiting := enqueueDue(t, 1)
	NewPendingRunDispatcher(waiting, rejectedPendingExecutor{ErrRoutineChanged}, nil).fireOne(t.Context(), PendingRun{ID: "pa"})
	if pr, err := waiting.Get(t.Context(), "w", "pa"); err != nil || pr.Status != "pending" || pr.NextAttemptAt == nil {
		t.Errorf("waiting start: %+v (%v)", pr, err)
	}

	// A start with neither an end nor a limit of its own does not try forever,
	// even with its run already named.
	if _, err := waiting.db.ExecContext(t.Context(), `UPDATE pending_runs SET run_id='run_named', dispatch_attempts=?, next_attempt_at=NULL WHERE id='pa'`, maxPendingAttemptsWithoutTTL-1); err != nil {
		t.Fatal(err)
	}
	NewPendingRunDispatcher(waiting, rejectedPendingExecutor{ErrRoutineChanged}, nil).fireOne(t.Context(), PendingRun{ID: "pa"})
	if pr, err := waiting.Get(t.Context(), "w", "pa"); err != nil || pr.Status != "failed" || !strings.Contains(pr.LastError, "moving between crews") {
		t.Errorf("tenth start: %+v (%v)", pr, err)
	}

	// One that met a version nobody approved ends, and says who starts it next.
	refused := enqueueDue(t, 1)
	NewPendingRunDispatcher(refused, rejectedPendingExecutor{ErrVersionNotApproved}, nil).fireOne(t.Context(), PendingRun{ID: "pa"})
	if pr, err := refused.Get(t.Context(), "w", "pa"); err != nil || pr.Status != "failed" || pr.ReasonCode != "version_not_approved" || pr.NextAttemptAt != nil || !strings.Contains(pr.LastError, "somebody has to start the routine again") {
		t.Errorf("start without an approval: %+v (%v)", pr, err)
	}
}

// A live routine goes on after the upgrade, and can be approved, when
// head_version names another version than the one with its content (#996), and
// when that content is none of the versions kept.
func TestALiveRoutineWithAStaleHeadGoesOn(t *testing.T) {
	migration, err := os.ReadFile("../database/migrations/20261225021448_routine_version_approvals.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, backfill, ok := strings.Cut(string(migration), "INSERT OR IGNORE INTO")
	if !ok {
		t.Fatal("the migration has no backfill")
	}
	for name, drift := range map[string]string{
		"repeated": ``,
		"unkept":   `DELETE FROM pipeline_versions WHERE version=1`,
	} {
		db, store, p := approvalRig(t)
		saveResumePipeline(t, store, "r", strings.Replace(riskyRecipe, "say it", "say more", 1))
		for _, q := range []string{`DELETE FROM routine_version_approvals`, drift} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`UPDATE pipelines SET definition_json=?, definition_hash=? WHERE id=? AND head_version=2`, p.DefinitionJSON, p.DefinitionHash, p.ID); err != nil {
			t.Fatal(err)
		}
		run := func() error {
			runner := newMockRunner()
			res, err := NewExecutor(store, NewResolver(db), runner, &captureEmitter{}).Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
			if err == nil && (res.Status != "COMPLETED" || len(runner.calls) != 1 || !strings.Contains(runner.calls[0].Prompt, "say it")) {
				t.Errorf("%s: %s %s, calls %+v", name, res.Status, res.ErrorMessage, runner.calls)
			}
			return err
		}
		if err := run(); !errors.Is(err, ErrVersionNotApproved) {
			t.Errorf("%s without a row: %v", name, err)
		}
		if _, err := db.Exec("INSERT OR IGNORE INTO" + backfill); err != nil {
			t.Fatal(err)
		}
		if err := run(); err != nil {
			t.Errorf("%s after the upgrade: %v", name, err)
		}
		// Version 2 was not live, so its number alone gives it nothing.
		if err := store.CheckVersionApproved(t.Context(), "ws_test", p.ID, 2); !errors.Is(err, ErrVersionNotApproved) {
			t.Errorf("%s, version 2: %v", name, err)
		}
		if _, err := db.Exec(`DELETE FROM routine_version_approvals`); err != nil {
			t.Fatal(err)
		}
		if err := store.ActivateReviewed(t.Context(), p, "user_reviewer"); err != nil {
			t.Fatal(err)
		}
		if err := run(); err != nil {
			t.Errorf("%s approved by a person: %v", name, err)
		}
	}
}

// What a person approved belongs to the crew they reviewed it in.
func TestAnApprovalOfAMovedRoutineIsRefused(t *testing.T) {
	db, store, p := approvalRig(t)
	if _, err := db.Exec(`DELETE FROM routine_version_approvals`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE pipelines SET author_crew_id='crew_b'`); err != nil {
		t.Fatal(err)
	}
	for name, approve := range map[string]func() error{
		"version": func() error {
			return store.ApproveVersion(t.Context(), "ws_test", p.ID, 1, p.DefinitionHash, p.AuthorCrewID, "user_reviewer")
		},
		"live": func() error { return store.ActivateReviewed(t.Context(), p, "user_reviewer") },
	} {
		if err := approve(); !errors.Is(err, ErrRoutineChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var rows int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM routine_version_approvals) + (SELECT COUNT(*) FROM audit_logs WHERE action='routine.version_approved' AND entity_id=?)`, p.ID).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("%d rows (%v), want only the audit entry of the first save", rows, err)
	}
}

// Only the words and the model of an agent step may differ from what was
// approved.
func TestAChangedStepStaysWithinTheApprovedVersion(t *testing.T) {
	const recipe = `{"dsl_version":"1.0","name":"r","egress_targets":["a.example.com"],"steps":[
		{"id":"t","type":"agent_run","agent_slug":"agent_lead","prompt":"say it"},
		{"id":"h","type":"http","http":{"method":"GET","url":"https://a.example.com/","headers":{"X":"{{ secrets.ONE }}"}}}]}`
	for name, c := range map[string]struct {
		from, to string
		want     bool
	}{
		"nothing":     {"say it", "say it", true},
		"prompt":      {"say it", "say more", true},
		"model":       {`"prompt"`, `"model_override":"claude-x","prompt"`, true},
		"address":     {"https://a.example.com/", "https://a.example.com/other", false},
		"host":        {`["a.example.com"]`, `["a.example.com","b.example.com"]`, false},
		"credential":  {"secrets.ONE", "secrets.TWO", false},
		"agent":       {`"agent_slug":"agent_lead"`, `"agent_slug":"agent_b_lead"`, false},
		"integration": {`"steps"`, `"integrations_required":["github"],"steps"`, false},
	} {
		approved, err := Parse([]byte(recipe))
		if err != nil {
			t.Fatal(err)
		}
		runs, err := Parse([]byte(strings.Replace(recipe, c.from, c.to, 1)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, err := withinApproved(approved, runs); err != nil || got != c.want {
			t.Errorf("%s: %v %v, want %v", name, got, err, c.want)
		}
	}
}

// An approval and its signed journal entry are written together or not at all.
func TestAnApprovalIsInTheSignedJournal(t *testing.T) {
	db, store, p := approvalRig(t)
	const entries = `SELECT COUNT(*) FROM journal_entries WHERE actor_id='user_reviewer' AND entry_hash<>'' AND json_extract(payload,'$.action')='routine.version_approved' AND json_extract(payload,'$.entity_id')=?`
	count := func(q string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(entries, p.ID); n != 1 {
		t.Errorf("%d signed entries after the save, want 1", n)
	}
	if _, err := db.Exec(`DELETE FROM routine_version_approvals; CREATE TRIGGER no_journal BEFORE INSERT ON journal_entries BEGIN SELECT RAISE(ABORT,'journal is closed'); END`); err != nil {
		t.Fatal(err)
	}
	audits := count(`SELECT COUNT(*) FROM audit_logs`)
	if err := store.ApproveVersion(t.Context(), "ws_test", p.ID, 1, p.DefinitionHash, p.AuthorCrewID, "user_reviewer"); err == nil || !strings.Contains(err.Error(), "journal is closed") {
		t.Errorf("approve without a journal: %v", err)
	}
	if n := count(`SELECT COUNT(*) FROM routine_version_approvals`) + count(`SELECT COUNT(*) FROM audit_logs`) - audits; n != 0 {
		t.Errorf("%d rows left by the refused approval", n)
	}
}

// Only version_approval.go decides, so no other source writes the table.
func TestOnlyTheApprovalWritesAnApproval(t *testing.T) {
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "node_modules" || name == ".git" || name == "docs" {
				return filepath.SkipDir
			}
			return nil
		}
		// The replay repeats the migration for a restored older bundle.
		if name := filepath.Base(path); !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			name == "version_approval.go" || name == "migrate_restore_replay.go" {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, write := range []string{"INTO routine_version_approvals", "UPDATE routine_version_approvals"} {
			if strings.Contains(string(source), write) {
				t.Errorf("%s writes approvals of routine versions", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
