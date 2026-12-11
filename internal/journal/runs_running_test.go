package journal_test

import (
	"database/sql"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// runningRig writes raw journal rows on the migrated schema. Raw, because the
// cases include rows today's Writer refuses but an import or an older version
// may have left behind.
type runningRig struct {
	t    testing.TB
	db   *sql.DB
	rows int
	now  time.Time
}

func newRunningRig(t testing.TB) *runningRig {
	t.Helper()
	db := testutil.MigratedSQLDB(t)
	for _, ws := range []string{"ws-a", "ws-b"} {
		if _, err := db.Exec(`INSERT INTO workspaces(id, name, slug) VALUES (?, ?, ?)`, ws, ws, ws); err != nil {
			t.Fatal(err)
		}
		for _, agent := range []string{"one", "two"} {
			if _, err := db.Exec(`INSERT INTO agents(id, workspace_id, name, slug) VALUES (?, ?, ?, ?)`,
				ws+"-"+agent, ws, agent, agent); err != nil {
				t.Fatal(err)
			}
		}
	}
	return &runningRig{t: t, db: db, now: time.Now().UTC().Add(-240 * time.Hour).Truncate(time.Millisecond)}
}

// add writes one entry, a second after the previous one. Empty agent, actor or
// trace is stored as NULL, as the Writer does.
func (r *runningRig) add(ws, typ, agent, actor, trace, payload string) {
	r.t.Helper()
	r.rows++
	r.now = r.now.Add(time.Second)
	null := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	if _, err := r.db.Exec(`INSERT INTO journal_entries
		(id, workspace_id, agent_id, ts, entry_type, actor_type, actor_id, summary, payload, trace_id)
		VALUES (?, ?, ?, ?, ?, 'system', ?, 'x', ?, ?)`,
		fmt.Sprintf("e%d", r.rows), ws, null(agent), tsformat.Format(r.now), typ, null(actor), payload, null(trace)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *runningRig) start(ws, run string) {
	r.add(ws, "run.started", ws+"-one", "", run, `{"trigger_type":"USER","chat_id":"c-`+run+`","metadata":{"model":"m"}}`)
}

// oracle is what the live surfaces showed before: ListRuns with status RUNNING,
// every page, without the routine runs.
func (r *runningRig) oracle(ws string) []journal.RunAggregated {
	r.t.Helper()
	out := []journal.RunAggregated{}
	for offset := 0; ; offset += 100 {
		page, _, err := journal.ListRuns(r.t.Context(), r.db, journal.RunsQuery{
			WorkspaceID: ws, Status: journal.RunStatusRunning, Limit: 100, Offset: offset})
		if err != nil {
			r.t.Fatal(err)
		}
		for _, run := range page {
			if run.Kind == journal.RunKindAgent {
				out = append(out, run)
			}
		}
		if len(page) < 100 {
			return out
		}
	}
}

// check compares whole rows, order and limit with the oracle in both
// workspaces and returns the ids running in ws-a.
func (r *runningRig) check(label string) []string {
	r.t.Helper()
	var ids []string
	for _, ws := range []string{"ws-a", "ws-b"} {
		all := r.oracle(ws)
		for _, limit := range []int{1, 3, 50, 100} {
			got, err := journal.ListRunningAgentRuns(r.t.Context(), r.db, ws, limit)
			if err != nil {
				r.t.Fatal(err)
			}
			want := all[:min(limit, len(all))]
			if !reflect.DeepEqual(got, want) {
				r.t.Fatalf("%s: %s limit %d\n got %v\nwant %v", label, ws, limit, runIDsOf(got), runIDsOf(want))
			}
		}
		if ws == "ws-a" {
			ids = runIDsOf(all)
		}
	}
	return ids
}

func runIDsOf(runs []journal.RunAggregated) []string {
	ids := make([]string, 0, len(runs))
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestListRunningAgentRuns_RequiresWorkspace(t *testing.T) {
	if _, err := journal.ListRunningAgentRuns(t.Context(), nil, "", 50); err == nil {
		t.Fatal("want an error without a workspace")
	}
}

// One lifecycle per case, each compared with ListRuns and with a literal answer
// so that both queries being wrong the same way still fails.
func TestListRunningAgentRuns_Cases(t *testing.T) {
	const ws = "ws-a"
	cases := []struct {
		name  string
		write func(r *runningRig)
		want  []string
	}{
		{"nothing", func(r *runningRig) {}, []string{}},
		{"newest first", func(r *runningRig) { r.start(ws, "a"); r.start(ws, "b") }, []string{"b", "a"}},
		{"every terminal ends a run", func(r *runningRig) {
			for _, end := range []string{"completed", "failed", "cancelled", "timeout"} {
				r.start(ws, end)
				r.add(ws, "run."+end, ws+"-one", "", end, `{}`)
			}
		}, []string{}},
		{"duplicated start is one run", func(r *runningRig) {
			r.start(ws, "a")
			r.start(ws, "b")
			r.start(ws, "a")
		}, []string{"a", "b"}},
		{"duplicated start of a finished run", func(r *runningRig) {
			r.start(ws, "a")
			r.add(ws, "run.completed", ws+"-one", "", "a", `{}`)
			r.start(ws, "a")
		}, []string{}},
		{"resumed start keeps the original time", func(r *runningRig) {
			r.start(ws, "a")
			r.start(ws, "b")
			r.add(ws, "run.started", ws+"-one", "", "a", `{"resumed":true}`)
		}, []string{"b", "a"}},
		{"only a resumed start", func(r *runningRig) {
			r.add(ws, "run.started", ws+"-one", "", "a", `{"resumed":true}`)
		}, []string{}},
		{"start without trace_id", func(r *runningRig) {
			r.add(ws, "run.started", ws+"-one", "a", "", `{}`)
		}, []string{}},
		{"recovered stop hides the run", func(r *runningRig) {
			r.start(ws, "a")
			r.add(ws, "run.recovered_stop", ws+"-one", "", "a", `{}`)
		}, []string{}},
		{"recovered stop of another agent does not", func(r *runningRig) {
			r.start(ws, "a")
			r.add(ws, "run.recovered_stop", ws+"-two", "", "a", `{}`)
		}, []string{"a"}},
		{"recovered stop hides the terminal of its own agent only", func(r *runningRig) {
			r.start(ws, "a")
			r.add(ws, "run.completed", ws+"-two", "", "a", `{}`)
			r.add(ws, "run.recovered_stop", ws+"-two", "", "a", `{}`)
		}, []string{"a"}},
		{"routine without trace_id", func(r *runningRig) {
			r.add(ws, "pipeline.run.started", "", "p", "", `{}`)
		}, []string{}},
		{"routine with trace_id", func(r *runningRig) {
			r.add(ws, "pipeline.run.started", "", "p", "p", `{}`)
		}, []string{}},
		{"agent entries on a routine's trace belong to the routine", func(r *runningRig) {
			r.add(ws, "pipeline.run.started", "", "p", "", `{}`)
			r.start(ws, "p")
			r.add(ws, "pipeline.run.started", "", "q", "q", `{}`)
			r.start(ws, "q")
		}, []string{}},
		{"routine entry on an agent's trace but another actor", func(r *runningRig) {
			r.start(ws, "a")
			r.start(ws, "b")
			r.add(ws, "pipeline.run.started", "", "a", "elsewhere", `{}`)
		}, []string{"b", "a"}},
		{"another workspace", func(r *runningRig) {
			r.start(ws, "a")
			r.start("ws-b", "a")
			r.start("ws-b", "b")
			r.add("ws-b", "run.completed", "ws-b-one", "", "a", `{}`)
			r.add("ws-b", "pipeline.run.started", "", "a", "a", `{}`)
			r.add("ws-b", "run.recovered_stop", "ws-b-one", "", "a", `{}`)
		}, []string{"a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunningRig(t)
			tc.write(r)
			if got := r.check(tc.name); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("running = %v, want %v", got, tc.want)
			}
		})
	}
}

// The journal across a server restart: an agent run that outlives it, one the
// restart ends, and routines that resume and then finish or are cancelled.
func TestListRunningAgentRuns_AcrossRestart(t *testing.T) {
	const ws = "ws-a"
	for _, trace := range []bool{false, true} { // older routine entries carry no trace_id
		t.Run(fmt.Sprintf("routine trace_id %v", trace), func(t *testing.T) {
			r := newRunningRig(t)
			routine := func(typ, run, payload string) {
				tr := ""
				if trace {
					tr = run
				}
				r.add(ws, typ, "", run, tr, payload)
			}
			step := func(label string, want ...string) {
				t.Helper()
				if got := r.check(label); strings.Join(got, ",") != strings.Join(want, ",") {
					t.Fatalf("%s: running = %v, want %v", label, got, want)
				}
			}
			r.start(ws, "survives")
			routine("pipeline.run.started", "p1", `{}`)
			r.start(ws, "dies")
			routine("pipeline.run.started", "p2", `{}`)
			step("before restart", "dies", "survives")

			routine("pipeline.run.started", "p1", `{"resumed":true}`)
			routine("pipeline.run.started", "p2", `{"resumed":true}`)
			r.add(ws, "run.failed", ws+"-one", "", "dies", `{"error_message":"server restarted"}`)
			step("after restart", "survives")

			r.start(ws, "new")
			routine("pipeline.run.completed", "p1", `{}`)
			routine("pipeline.run.failed", "p2", `{"status":"CANCELLED"}`)
			step("routines ended", "new", "survives")

			r.add(ws, "run.completed", ws+"-one", "", "survives", `{}`)
			r.add(ws, "run.cancelled", ws+"-one", "", "new", `{}`)
			step("all ended")
		})
	}
}

// Random entries over few run ids in two workspaces, so that the shapes mix in
// ways the cases above do not list.
func TestListRunningAgentRuns_MatchesListRunsOnRandomJournals(t *testing.T) {
	types := []string{
		"run.started", "run.started", "run.started", "run.started", "run.completed", "run.failed", "run.cancelled",
		"run.timeout", "run.recovered_stop", "run.agent_span", "exec.command",
		"pipeline.run.started", "pipeline.run.completed", "pipeline.run.failed",
	}
	payloads := []string{`{}`, `{}`, `{"trigger_type":"USER"}`, `{"resumed":true}`, `{"status":"CANCELLED"}`}
	r := newRunningRig(t)
	seen := 0
	for seed := int64(1); seed <= 60; seed++ {
		rng := rand.New(rand.NewSource(seed))
		if _, err := r.db.Exec(`DELETE FROM journal_entries`); err != nil {
			t.Fatal(err)
		}
		for range 40 + rng.Intn(80) {
			ws := []string{"ws-a", "ws-b"}[rng.Intn(2)]
			id := func() string {
				if rng.Intn(6) == 0 {
					return ""
				}
				return fmt.Sprintf("run%02d", rng.Intn(40))
			}
			agent := []string{"", ws + "-one", ws + "-one", ws + "-two"}[rng.Intn(4)]
			actor, trace := id(), id()
			if actor == "" && trace == "" {
				actor = "run00"
			}
			r.add(ws, types[rng.Intn(len(types))], agent, actor, trace, payloads[rng.Intn(len(payloads))])
		}
		seen += len(r.check(fmt.Sprintf("seed %d", seed)))
	}
	if seen < 60 {
		t.Fatalf("only %d running runs over all seeds: the generator no longer tests anything", seen)
	}
}

// 0, 4 and more than a page of runs that started before thousands of finished
// ones, with every start written twice: the limit counts runs, not entries.
func TestListRunningAgentRuns_OldRunsBehindHistory(t *testing.T) {
	r := newRunningRig(t)
	tx, err := r.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	base := r.now.Add(24 * time.Hour)
	for i := range 3000 {
		run, kind := fmt.Sprintf("done%d", i), "run"
		if i%5 == 4 {
			kind = "pipeline.run"
		}
		for j, end := range []string{".started", ".completed"} {
			if _, err := tx.Exec(`INSERT INTO journal_entries
				(id, workspace_id, ts, entry_type, actor_type, actor_id, summary, trace_id)
				VALUES (?, 'ws-a', ?, ?, 'system', ?, 'x', ?)`, run+end,
				tsformat.Format(base.Add(time.Duration(2*i+j)*time.Second)), kind+end, run, run); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	running := 0
	for _, total := range []int{0, 4, 60, 120} {
		for ; running < total; running++ {
			r.start("ws-a", fmt.Sprintf("live%d", running))
			r.start("ws-a", fmt.Sprintf("live%d", running))
		}
		if got := r.check(fmt.Sprintf("%d running", total)); len(got) != total {
			t.Fatalf("%d running, want %d", len(got), total)
		}
	}
}

// The property is that no step reads the whole journal, not which index serves
// it: indexes on this table change. It is checked with the statistics of an
// empty table and of a filled one, since ANALYZE runs at startup.
func TestListRunningAgentRuns_PlanNeverScansTheJournal(t *testing.T) {
	r := newRunningRig(t)
	query, args := journal.RunningAgentRunsSQL("ws-a", 50)
	assertNoJournalScan := func(label string) {
		t.Helper()
		plan := explain(t, r.db, query, args...)
		if scans := journalScans(t, r.db, plan); len(scans) > 0 {
			t.Errorf("%s: the plan scans the journal: %q\n%s", label, scans, strings.Join(plan, "\n"))
		}
	}
	for _, wide := range []string{
		`SELECT id FROM journal_entries WHERE summary = 'x'`,
		`SELECT id FROM journal_entries WHERE trace_id > '' AND summary = 'x'`,
		`SELECT id FROM journal_entries WHERE workspace_id = 'ws-a' AND summary = 'x'`,
	} {
		if plan := explain(t, r.db, wide); len(journalScans(t, r.db, plan)) == 0 {
			t.Fatalf("the check accepts %s: %q", wide, plan)
		}
	}
	assertNoJournalScan("empty")
	for i := range 300 {
		run := fmt.Sprintf("r%d", i)
		r.start("ws-a", run)
		if i > 3 {
			r.add("ws-a", "run.completed", "ws-a-one", "", run, `{}`)
		}
		for range 5 {
			r.add("ws-a", "exec.command", "ws-a-one", "", run, `{}`)
		}
		r.add("ws-a", "pipeline.run.started", "", "p"+run, "", `{}`)
	}
	assertNoJournalScan("before ANALYZE")
	if _, err := r.db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	assertNoJournalScan("after ANALYZE")
}

func explain(t testing.TB, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil || len(plan) == 0 {
		t.Fatalf("no plan: %v", err)
	}
	return plan
}

// journalScans returns the plan steps that read the whole journal or a whole
// workspace. SEARCH alone proves nothing: "SEARCH s USING INDEX x (trace_id>?)"
// walks every traced entry. A step has to be narrowed by an equality on more
// than the workspace, unless its index holds only some entry types anyway.
// The query may walk its own small result, run_aggregates.
func journalScans(t testing.TB, db *sql.DB, plan []string) []string {
	t.Helper()
	var scans []string
	for _, step := range plan {
		if strings.HasPrefix(step, "SCAN ") && !strings.HasPrefix(step, "SCAN run_aggregates") {
			scans = append(scans, step)
		}
		if !strings.HasPrefix(step, "SEARCH ") {
			continue
		}
		if strings.Contains(strings.ReplaceAll(step, "workspace_id=?", ""), "=?") {
			continue
		}
		var partial bool
		if _, index, ok := strings.Cut(step, "INDEX "); ok && strings.Contains(step, "workspace_id=?") {
			if err := db.QueryRow(`SELECT COUNT(*) > 0 FROM sqlite_master WHERE type = 'index' AND name = ?
				AND sql LIKE '%WHERE%entry_type%'`, strings.Fields(index)[0]).Scan(&partial); err != nil {
				t.Fatal(err)
			}
		}
		if !partial {
			scans = append(scans, step)
		}
	}
	return scans
}
