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

	"github.com/crewship-ai/crewship/internal/inbox"
)

// One card for the workspace lists everything that is on and would be refused,
// says it once, and closes with the last of it.
func TestTheApprovalCardFollowsWhatIsRefused(t *testing.T) {
	r := newCircuitBreakerRig(t)
	seedKeptRoutine(t, r.db, "pipe_child", "child", riskyRecipe)
	seedKeptRoutine(t, r.db, "pipe_parent", "parent", fmt.Sprintf(callsDSL, "child"))
	sched := r.saveScheduleWithMax(t, "pipe_parent", 2)
	exec := func(q string) {
		t.Helper()
		if _, err := r.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	installTriggerSchema(t, r.db)
	exec(`INSERT INTO pipeline_webhooks VALUES ('wh', 'ws_test', 'deploy', 'pipe_child', NULL, 1, NULL), ('off', 'ws_test', 'switched off', 'pipe_child', NULL, 0, NULL)`)
	sync := func() []string { return syncApprovalCards(t, r.db) }
	const approve = `INSERT INTO routine_version_approvals (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
		SELECT id, workspace_id, head_version, definition_hash, COALESCE(author_crew_id,''), 'approved', 'user_reviewer', '2026-01-01' FROM pipelines WHERE slug='child'`
	exec(`DELETE FROM routine_version_approvals`)
	got := sync()
	if len(got) != 1 || !strings.Contains(got[0], "Schedule **cb-sched** starts `parent`, which calls `child`: version 1 of `child` needs approval; `crewship routine approve child --version 1`") ||
		!strings.Contains(got[0], "Webhook **deploy** starts `child`: version 1 of `child` needs approval") || strings.Contains(got[0], "switched off") {
		t.Fatalf("cards %q", got)
	}
	exec(`UPDATE inbox_items SET state='read'`)
	sync()
	var state string
	if err := r.db.QueryRow(`SELECT state FROM inbox_items`).Scan(&state); err != nil || state != "read" {
		t.Errorf("the same card again: %s (%v)", state, err)
	}
	// A person closed it: it stays closed while it would say the same.
	exec(`UPDATE inbox_items SET state='resolved', resolved_action='acknowledged'`)
	if got := sync(); len(got) != 0 {
		t.Errorf("after a person closed it: %q", got)
	}
	exec(`UPDATE inbox_items SET state='unread', resolved_action=NULL`)
	exec(approve)
	if got := sync(); len(got) != 0 {
		t.Errorf("after the approval: %q", got)
	}
	exec(`DELETE FROM routine_version_approvals`)
	if got := sync(); len(got) != 1 {
		t.Errorf("refused again: %q", got)
	}
	// The schedule's own card closes with it.
	row, err := r.store.GetByID(t.Context(), sched.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.scheduler.fireOne(t.Context(), row)
	if got := sync(); len(got) != 2 {
		t.Errorf("after the schedule met it: %q", got)
	}
	exec(`UPDATE pipeline_schedules SET enabled=0; UPDATE pipeline_webhooks SET enabled=0`)
	if got := sync(); len(got) != 0 {
		t.Errorf("with both switched off: %q", got)
	}
}

func installTriggerSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`ALTER TABLE workspaces ADD COLUMN deleted_at TEXT;
		CREATE TABLE pipeline_webhooks (id TEXT, workspace_id TEXT, name TEXT, target_pipeline_id TEXT, target_pipeline_version INTEGER, enabled INTEGER, deleted_at TEXT);`); err != nil {
		t.Fatal(err)
	}
}

func syncApprovalCards(t *testing.T, db *sql.DB) []string {
	t.Helper()
	if err := SyncApprovalCards(t.Context(), db, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	return approvalCards(t, db)
}

// A schedule's card is about one refusal. It closes once that one is gone, even
// when the same schedule meets another.
func TestAScheduleCardClosesWithItsOwnRefusal(t *testing.T) {
	const both = `{"dsl_version":"1.0","name":"both","steps":[{"id":"a","type":"call_pipeline","pipeline_slug":"a"},{"id":"b","type":"call_pipeline","pipeline_slug":"b"}]}`
	approve := func(slug string) string {
		return `INSERT INTO routine_version_approvals (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
			SELECT id, workspace_id, head_version, definition_hash, COALESCE(author_crew_id,''), 'approved', 'user_reviewer', '2026-01-01' FROM pipelines WHERE slug='` + slug + `'`
	}
	for name, c := range map[string]struct{ before, change, own, all string }{
		"one of two called routines approved": {``, approve("a"), "", "version 1 of `b` needs approval"},
		"the wake routine is still refused": {`UPDATE pipeline_schedules SET target_pipeline_id='pipe_a', wake_pipeline_id='pipe_b', wake_fail_closed=0`,
			approve("a"), "", "version 1 of `b` needs approval"},
		"the schedule starts another routine": {`UPDATE pipeline_schedules SET target_pipeline_id='pipe_a'`,
			`UPDATE pipeline_schedules SET target_pipeline_id='pipe_b'`, "", "version 1 of `b` needs approval"},
		"nothing changed": {``, `SELECT 1`, "version 1 of `a` needs approval", "version 1 of `b` needs approval"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCircuitBreakerRig(t)
			installTriggerSchema(t, r.db)
			seedKeptRoutine(t, r.db, "pipe_a", "a", riskyRecipe)
			seedKeptRoutine(t, r.db, "pipe_b", "b", riskyRecipe)
			seedKeptRoutine(t, r.db, "pipe_both", "both", both)
			sched := r.saveScheduleWithMax(t, "pipe_both", 2)
			for _, q := range []string{`DELETE FROM routine_version_approvals`, c.before} {
				if _, err := r.db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			row, err := r.store.GetByID(t.Context(), sched.ID)
			if err != nil {
				t.Fatal(err)
			}
			r.scheduler.fireOne(t.Context(), row)
			if got := syncApprovalCards(t, r.db); len(got) != 2 || !strings.Contains(got[0], "version 1 of `a` needs approval") {
				t.Fatalf("before: %q", got)
			}
			if _, err := r.db.Exec(c.change); err != nil {
				t.Fatal(err)
			}
			got := syncApprovalCards(t, r.db)
			own := len(got) == 2 && strings.Contains(got[0], c.own)
			if own != (c.own != "") || len(got) == 0 || !strings.Contains(got[len(got)-1], c.all) {
				t.Errorf("after: %q", got)
			}
		})
	}
}

// Each refusal says what helps against it, and names a command only where that
// command works. A schedule's card and the workspace's card agree.
func TestARefusalSaysWhatHelps(t *testing.T) {
	for name, c := range map[string]struct{ change, want, never string }{
		"nobody approved it":      {`DELETE FROM routine_version_approvals`, "`crewship routine approve risky --version 1`", "step-override"},
		"not one of its versions": {`DELETE FROM routine_version_approvals; DELETE FROM pipeline_versions`, "save the routine again", "routine approve"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCircuitBreakerRig(t)
			installTriggerSchema(t, r.db)
			seedKeptRoutine(t, r.db, "pipe_risky", "risky", riskyRecipe)
			sched := r.saveScheduleWithMax(t, "pipe_risky", 2)
			for _, q := range []string{`INSERT INTO routine_version_approvals (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
				SELECT id, workspace_id, head_version, definition_hash, COALESCE(author_crew_id,''), 'approved', 'user_reviewer', '2026-01-01' FROM pipelines`, c.change} {
				if _, err := r.db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			row, err := r.store.GetByID(t.Context(), sched.ID)
			if err != nil {
				t.Fatal(err)
			}
			r.scheduler.fireOne(t.Context(), row)
			got := syncApprovalCards(t, r.db)
			if len(got) != 2 {
				t.Fatalf("cards %q", got)
			}
			for _, card := range got {
				if !strings.Contains(card, c.want) || strings.Contains(card, c.never) || strings.Contains(card, "--version 0") {
					t.Errorf("card %s", card)
				}
			}
		})
	}
}

// An override of an agent step is no reason to refuse or to ask. A recipe that
// differs in more is, and approving its version again would not help.
func TestAChangedStepIsNotToldToApprove(t *testing.T) {
	r := newCircuitBreakerRig(t)
	installTriggerSchema(t, r.db)
	seedKeptRoutine(t, r.db, "pipe_risky", "risky", riskyRecipe)
	sched := r.saveScheduleWithMax(t, "pipe_risky", 2)
	if _, err := r.db.Exec(`INSERT OR REPLACE INTO routine_version_approvals (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
			SELECT id, workspace_id, head_version, definition_hash, COALESCE(author_crew_id,''), 'approved', 'user_reviewer', '2026-01-01' FROM pipelines;
		INSERT INTO routine_step_overrides (pipeline_id, workspace_id, step_id, prompt, updated_at) VALUES ('pipe_risky', 'ws_test', 't', 'use {{ secrets.NEW_TOKEN }}', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	row, err := r.store.GetByID(t.Context(), sched.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.scheduler.fireOne(t.Context(), row)
	if row, err = r.store.GetByID(t.Context(), sched.ID); err != nil || row.LastStatus != "COMPLETED" || len(syncApprovalCards(t, r.db)) != 0 {
		t.Errorf("with an override: %+v (%v), cards %q", row, err, approvalCards(t, r.db))
	}

	changed, err := Parse([]byte(strings.Replace(riskyRecipe, "a.example.com", "b.example.com", 1)))
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.deps.Store.GetByID(t.Context(), "pipe_risky")
	if err != nil {
		t.Fatal(err)
	}
	var refused *VersionRefused
	if err := (RunInput{}).checkVersion(t.Context(), r.db, p, changed); !errors.As(err, &refused) || refused.cause != causeChangedStep ||
		strings.Contains(refused.fix(), "routine approve") || !strings.Contains(refused.fix(), "step-override list risky") {
		t.Errorf("another host: %v, %+v", err, refused)
	}
}

type duringPass struct {
	sqlExecQuerier
	do func()
}

func (d *duringPass) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if d.do != nil {
		d.do()
		d.do = nil
	}
	return d.sqlExecQuerier.QueryContext(ctx, q, args...)
}

// A pass closes only the cards it read, as it read them. A schedule that is
// refused meanwhile keeps its card, be it for another reason or the same one.
func TestAPassDoesNotCloseARefusalThatCameMeanwhile(t *testing.T) {
	db := newCircuitBreakerRig(t).db
	installTriggerSchema(t, db)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	raise := func(source, about string) {
		t.Helper()
		if err := raiseApprovalCard(t.Context(), db, logger, inbox.Item{WorkspaceID: "ws_test", SourceID: source, Title: about, Payload: map[string]any{}}, about); err != nil {
			t.Fatal(err)
		}
	}
	freeze := func() {
		t.Helper()
		if _, err := db.Exec(`UPDATE inbox_items SET updated_at = '2026-01-01'`); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		meanwhile, want string
		old             bool // the card is from before cards had a revision
	}{
		"another reason":               {meanwhile: "another", want: "another unread"},
		"the same reason":              {meanwhile: "the same", want: "the same read"},
		"the same reason, an old card": {meanwhile: "the same", want: "the same read", old: true},
		"nothing":                      {want: ""},
		"nothing, an old card":         {want: "", old: true},
	} {
		if _, err := db.Exec(`DELETE FROM inbox_items`); err != nil {
			t.Fatal(err)
		}
		raise(approvalCardSchedule+"s", "the same")
		// Two of these are not cards of ours.
		if _, err := db.Exec(`UPDATE inbox_items SET state = 'read';
			INSERT INTO inbox_items (id, workspace_id, kind, source_id, title, state, priority, blocking, payload_json, created_at, updated_at) VALUES
			('like', 'ws_test', 'escalation', 'routineXapproval:schedule:s', 'like', 'unread', 'high', 0, '{"subkind":"routine_approval"}', '2026-01-01', '2026-01-01'),
			('kind', 'ws_test', 'escalation', 'routine_approval:schedule:other', 'kind', 'unread', 'high', 0, '{}', '2026-01-01', '2026-01-01')`); err != nil {
			t.Fatal(err)
		}
		if c.old {
			if _, err := db.Exec(`UPDATE inbox_items SET payload_json = json_remove(payload_json, '$.revision')`); err != nil {
				t.Fatal(err)
			}
		}
		// The clock says the same before and after.
		freeze()
		q := &duringPass{sqlExecQuerier: db, do: func() {
			if c.meanwhile != "" {
				raise(approvalCardSchedule+"s", c.meanwhile)
				freeze()
			}
		}}
		if err := refreshApprovalCards(t.Context(), db, q, logger); err != nil {
			t.Fatal(err)
		}
		var got string
		var others, unread int
		if err := db.QueryRow(`SELECT COALESCE(MAX(CASE WHEN source_id = 'routine_approval:schedule:s' THEN title || ' ' || state END), ''),
			COUNT(CASE WHEN id IN ('like', 'kind') THEN 1 END), COUNT(CASE WHEN state = 'unread' THEN 1 END)
			FROM inbox_items WHERE state != 'resolved'`).Scan(&got, &others, &unread); err != nil {
			t.Fatal(err)
		}
		wantUnread := 2
		if c.meanwhile == "another" {
			wantUnread = 3
		}
		if got != c.want || others != 2 || unread != wantUnread {
			t.Errorf("%s: %q, %d other cards, %d unread; want %q, 2, %d", name, got, others, unread, c.want, wantUnread)
		}
	}
}

// Two workspaces can have routines of the same name. What is refused in one says
// nothing about the other.
func TestApprovalCardsStayInTheirWorkspace(t *testing.T) {
	r := newCircuitBreakerRig(t)
	installTriggerSchema(t, r.db)
	seedKeptRoutine(t, r.db, "pipe_child", "child", riskyRecipe)
	seedKeptRoutine(t, r.db, "pipe_parent", "parent", fmt.Sprintf(callsDSL, "child"))
	if _, err := r.db.Exec(`DELETE FROM routine_version_approvals;
		INSERT INTO workspaces (id) VALUES ('ws_other');
		INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash)
			SELECT 'other_'||id, 'ws_other', slug, name, definition_json, definition_hash FROM pipelines;
		INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id, created_at)
			SELECT 'other_'||id, 'other_'||pipeline_id, version, definition_json, definition_hash, author_type, author_id, created_at FROM pipeline_versions;
		INSERT INTO routine_version_approvals (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
			SELECT id, workspace_id, head_version, definition_hash, COALESCE(author_crew_id,''), 'approved', 'user_reviewer', '2026-01-01' FROM pipelines WHERE workspace_id='ws_other';
		INSERT INTO pipeline_webhooks VALUES ('here', 'ws_test', 'here', 'pipe_parent', NULL, 1, NULL), ('there', 'ws_other', 'there', 'other_pipe_parent', NULL, 1, NULL)`); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		syncApprovalCards(t, r.db)
		var got string
		if err := r.db.QueryRow(`SELECT COALESCE(group_concat(workspace_id), '') FROM inbox_items WHERE state != 'resolved'`).Scan(&got); err != nil || got != want {
			t.Errorf("cards in %q (%v), want %q", got, err, want)
		}
	}
	check("ws_test")
	// And the other way round, so the order of the workspaces does not matter.
	if _, err := r.db.Exec(`UPDATE routine_version_approvals SET workspace_id='ws_test', pipeline_id=substr(pipeline_id, 7)`); err != nil {
		t.Fatal(err)
	}
	check("ws_other")
}

type countingQueries struct {
	sqlExecQuerier
	n int
}

func (c *countingQueries) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	c.n++
	return c.sqlExecQuerier.QueryContext(ctx, q, args...)
}

func (c *countingQueries) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	c.n++
	return c.sqlExecQuerier.QueryRowContext(ctx, q, args...)
}

// The pass runs every minute, so it reads a routine once and not once for each
// trigger that leads to it.
func TestTheApprovalPassReadsEachRoutineOnce(t *testing.T) {
	const depth, triggers = 10, 300
	r := newCircuitBreakerRig(t)
	installTriggerSchema(t, r.db)
	for i := 1; i <= depth; i++ {
		definition := riskyRecipe
		if i < depth {
			definition = fmt.Sprintf(callsDSL, fmt.Sprintf("r%d", i+1))
		}
		seedKeptRoutine(t, r.db, fmt.Sprintf("pipe_%d", i), fmt.Sprintf("r%d", i), definition)
	}
	if _, err := r.db.Exec(`DELETE FROM routine_version_approvals`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < triggers; i++ {
		if _, err := r.db.Exec(`INSERT INTO pipeline_webhooks VALUES (?, 'ws_test', 'hook', 'pipe_1', NULL, 1, NULL)`, fmt.Sprintf("wh%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	q := &countingQueries{sqlExecQuerier: r.db}
	blocked, err := (&refusalPass{q: q, started: map[string]*refusalNode{}, called: map[string]*refusalNode{}}).blocked(t.Context())
	if err != nil || len(blocked) != triggers {
		t.Fatalf("%d refusals (%v), want %d", len(blocked), err, triggers)
	}
	if q.n > 4*depth {
		t.Errorf("%d queries for %d triggers on a chain of %d", q.n, triggers, depth)
	}
	t.Logf("%d queries", q.n)
	syncApprovalCards(t, r.db)
	var payload, body int
	if err := r.db.QueryRow(`SELECT length(payload_json), length(body_md) FROM inbox_items`).Scan(&payload, &body); err != nil || payload > 300 || body > 5000 {
		t.Errorf("a card of %d + %d characters (%v)", payload, body, err)
	}
}
