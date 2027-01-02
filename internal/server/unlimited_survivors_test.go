package server

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// The server crashed and nobody recorded the end of a run without a time limit.
// Backups wait for it only while its process is found at work.
func TestACrashedRunWithoutALimitDoesNotHoldBackupsForGood(t *testing.T) {
	for name, tc := range map[string]struct {
		container string // recorded with the run
		answer    string
		err       error
		limited   bool
		waits     bool // an hour later
	}{
		"still at work":               {container: "runtime", answer: "PRESENT", waits: true},
		"runtime does not answer":     {container: "runtime", err: errors.New("unavailable")},
		"no container on record":      {answer: "PRESENT"},
		"a run with a limit, at work": {container: "runtime", answer: "PRESENT", limited: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServerWithDeps(t)
			c := &recoveredProbeContainer{mockContainer: &mockContainer{}, answer: tc.answer, err: tc.err}
			s.container, s.orchestrator = c, orchestrator.New(c, s.state, s.logger)
			mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('rw','Recovery','rw')`)
			mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status,timeout_seconds) VALUES('a','rw','Agent','a','RUNNING',0)`)
			seedRecoveryTrace(t, s, "crashed", "a")
			mustExec(t, s.db, `UPDATE journal_entries SET ts=strftime('%Y-%m-%dT%H:%M:%fZ','now','-5 hours') WHERE trace_id='crashed'`)
			ends := orchestrator.NoRunEnd
			if tc.limited {
				ends = time.Now().Add(10 * time.Minute)
			}
			mustExec(t, s.db, `INSERT INTO agent_run_ends(run_id,workspace_id,agent_id,ends_at) VALUES('crashed','rw','a',?)`, tsformat.Format(ends))
			raw, err := json.Marshal(orchestrator.RunState{ID: "crashed", AgentID: "a", AgentSlug: "a", ContainerID: tc.container, Status: "running", NoTimeLimit: !tc.limited})
			if err != nil {
				t.Fatal(err)
			}
			setRuntimeRecord(t, s, "crashed", raw)
			busy := func() bool {
				t.Helper()
				n, _, err := backup.InstanceBusy(s.db)(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				return n > 0
			}

			s.recoverOrphanedRuns(t.Context())
			if got := recoveryTerminalCount(t, s, "crashed"); got != 0 {
				t.Fatalf("recovery recorded an end it cannot know: %d", got)
			}
			if !busy() {
				t.Fatal("right after the restart the run does not count")
			}
			// The hour is over; the next pass looks at the process.
			mustExec(t, s.db, `UPDATE agent_run_ends SET ends_at=strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 seconds')`)
			s.reconcileRecoveredRuntimes(t.Context())
			if got := busy(); got != tc.waits {
				t.Fatalf("an hour later the backup waits: %v, want %v", got, tc.waits)
			}
		})
	}
}

// A run that has a work item is judged by the item, so its record stays.
func TestBoundingSurvivorsLeavesRunsWithAWorkItem(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('rw','Recovery','rw')`)
	mustExec(t, s.db, `INSERT INTO work_items(id,workspace_id,source,state,eligible_at,created_at,updated_at) VALUES('w','rw','webhook','running','x','x','x')`)
	mustExec(t, s.db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at) VALUES('owned','w',1,1,'x','x','x','x')`)
	never := tsformat.Format(orchestrator.NoRunEnd)
	for _, run := range []string{"owned", "bare"} {
		mustExec(t, s.db, `INSERT INTO agent_run_ends(run_id,workspace_id,agent_id,ends_at) VALUES(?,'rw','a',?)`, run, never)
	}
	if err := s.boundUnlimitedSurvivors(t.Context()); err != nil {
		t.Fatal(err)
	}
	for run, kept := range map[string]bool{"owned": true, "bare": false} {
		var ends string
		if err := s.db.QueryRow(`SELECT ends_at FROM agent_run_ends WHERE run_id=?`, run).Scan(&ends); err != nil {
			t.Fatal(err)
		}
		if (ends == never) != kept {
			t.Errorf("%s ends at %s", run, ends)
		}
	}
}
