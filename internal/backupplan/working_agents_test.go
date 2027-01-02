package backupplan

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// The real schema and the values the product writes: an agent at work puts a
// backup off, a status left behind without a run does not.
func TestBackupWaitsOnlyForAgentsWithARun(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		age          string // when the run started; empty: no run
		limit        int
		end          string
		busy, stale  bool
	}{
		{name: "working", status: "RUNNING", age: "-5 minutes", limit: 1800, busy: true},
		{name: "working within a long limit", status: "RUNNING", age: "-5 hours", limit: 6 * 3600, busy: true},
		{name: "working, default limit", status: "RUNNING", age: "-5 minutes", busy: true},
		{name: "status left behind without a run", status: "RUNNING", limit: 1800, stale: true},
		{name: "status left behind after the end", status: "RUNNING", age: "-5 minutes", limit: 1800, end: "run.failed", stale: true},
		{name: "run long past its limit", status: "RUNNING", age: "-5 hours", limit: 1800, stale: true},
		{name: "idle", status: "IDLE", age: "-5 minutes", limit: 1800, end: "run.completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.MigratedSQLDB(t)
			for _, q := range []string{
				`INSERT INTO workspaces (id, name, slug) VALUES ('ws', 'W', 'w')`,
				`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew', 'ws', 'C', 'c')`,
			} {
				testutil.MustExec(t, db, q)
			}
			testutil.MustExec(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug, status, timeout_seconds)
				VALUES ('agent', 'ws', 'crew', 'A', 'a', ?, ?)`, tc.status, tc.limit)
			entry := func(id, kind, age string) {
				testutil.MustExec(t, db, `INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, ts, entry_type, actor_type, summary, trace_id)
					VALUES (?, 'ws', 'crew', 'agent', strftime('%Y-%m-%dT%H:%M:%fZ','now',?), ?, 'agent', 'x', 'run')`, id, age, kind)
			}
			if tc.age != "" {
				entry("start", "run.started", tc.age)
			}
			if tc.end != "" {
				entry("end", tc.end, "-1 minutes")
			}
			for _, ids := range [][]string{nil, {"ws"}} {
				busy, detail, err := (DBBusy{DB: db}).Busy(t.Context(), ids)
				if err != nil || busy != tc.busy || strings.Contains(detail, "marked as working without a run") != tc.stale {
					t.Errorf("workspaces %v: busy=%v detail=%q err=%v", ids, busy, detail, err)
				}
			}
			n, what, err := backup.InstanceBusy(db)(t.Context())
			if err != nil || (n > 0) != tc.busy {
				t.Errorf("instance: n=%d what=%q err=%v", n, what, err)
			}
		})
	}
}

// An agent without a time limit stays at work for the backup as long as its
// work does, and the wait names it. With no work item, the end recorded for the
// run says so; an item that is over does not.
func TestBackupWaitsForAnAgentWithoutATimeLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		state    string // of the work item; empty: none
		recorded bool
		ended    string // what confirms the end of the run
		busy     bool
	}{
		"after a restart, end not confirmed": {state: "needs_reconciliation", recorded: true, busy: true},
		"after a restart, runtime gone":      {state: "needs_reconciliation", recorded: true, ended: `runtime_end_confirmed_at='x'`},
		"after a restart, closed":            {state: "needs_reconciliation", recorded: true, ended: `run_status='FAILED'`},
		"after a restart, long unproven":     {state: "needs_reconciliation"},
		"live work item":                     {state: "running", busy: true},
		"work item about to start":           {state: "starting", busy: true},
		"work item over":                     {state: "succeeded"},
		"no work item, recorded end":         {recorded: true, busy: true},
		"no work item, nothing on file":      {},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.MigratedSQLDB(t)
			for _, q := range []string{
				`INSERT INTO workspaces (id, name, slug) VALUES ('ws', 'W', 'w')`,
				`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew', 'ws', 'C', 'c')`,
				`INSERT INTO agents (id, workspace_id, crew_id, name, slug, status, timeout_seconds) VALUES ('agent', 'ws', 'crew', 'A', 'scout', 'RUNNING', 0)`,
				`INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, ts, entry_type, actor_type, summary, trace_id)
					VALUES ('start', 'ws', 'crew', 'agent', strftime('%Y-%m-%dT%H:%M:%fZ','now','-3 hours'), 'run.started', 'agent', 'x', 'run')`,
			} {
				testutil.MustExec(t, db, q)
			}
			if tc.state != "" {
				testutil.MustExec(t, db, `INSERT INTO work_items (id, workspace_id, source, agent_id, crew_id, state, eligible_at, created_at, updated_at)
					VALUES ('item', 'ws', 'chat', 'agent', 'crew', ?, 'x', 'x', 'x')`, tc.state)
				testutil.MustExec(t, db, `INSERT INTO work_attempts (run_id, work_id, attempt, generation, lease_owner, lease_expires_at, heartbeat_at, started_at)
					VALUES ('run', 'item', 1, 1, 'o', 'x', 'x', 'x')`)
				if tc.ended != "" {
					testutil.MustExec(t, db, `UPDATE work_attempts SET `+tc.ended)
				}
			}
			if tc.recorded {
				testutil.MustExec(t, db, `INSERT INTO agent_run_ends (run_id, workspace_id, agent_id, ends_at) VALUES ('run', 'ws', 'agent', '9999-12-31T00:00:00.000Z')`)
			}
			busy, detail, err := (DBBusy{DB: db}).Busy(t.Context(), []string{"ws"})
			if err != nil || busy != tc.busy || strings.Contains(detail, "scout for 3h") != tc.busy {
				t.Errorf("busy=%v detail=%q err=%v, want busy %v", busy, detail, err, tc.busy)
			}
		})
	}
}
