package orchestrator

import (
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// A person who stops an agent at work on an issue decides what happens next. A
// Lead review would hand the same work out again.
func TestStoppedIssueWorkWaitsForAPerson(t *testing.T) {
	type attempt struct {
		by, result string
		generation int
	}
	type worker struct {
		status, outcome string
		attempts        []attempt
	}
	const stopResult = `{"metadata":{"reason":"canceled","stop_origin":"agent_stop"}}`
	done := worker{"COMPLETED", OutcomeSucceeded, []attempt{{generation: 1}}}
	stopped := worker{"CANCELLED", "", []attempt{{by: "agent_stop", generation: 1}}}

	for name, tc := range map[string]struct {
		workers []worker
		review  bool
	}{
		"stopped":                             {[]worker{stopped}, false},
		"stopped and recorded as failed":      {[]worker{{"FAILED", OutcomeFailed, []attempt{{by: "agent_stop", generation: 1}}}}, false},
		"stop known only after a restart":     {[]worker{{"CANCELLED", "", []attempt{{result: stopResult, generation: 1}}}}, false},
		"one of several workers":              {[]worker{done, stopped, done}, false},
		"finished before the stop":            {[]worker{{"COMPLETED", OutcomeSucceeded, []attempt{{by: "agent_stop", generation: 1}}}}, true},
		"crash":                               {[]worker{{"FAILED", OutcomeFailed, []attempt{{result: `{"error_message":"exit 1"}`, generation: 1}}}}, true},
		"work cancelled for another reason":   {[]worker{{"CANCELLED", "", []attempt{{by: "user-1", generation: 1}}}}, true},
		"unreadable result":                   {[]worker{{"FAILED", OutcomeFailed, []attempt{{result: `{`, generation: 1}}}}, true},
		"stop of an attempt that was retried": {[]worker{{"FAILED", OutcomeFailed, []attempt{{by: "agent_stop", generation: 1}, {generation: 2}}}}, true},
		"never started":                       {[]worker{{"CANCELLED", "", nil}}, true},
		"all done":                            {[]worker{done, done}, true},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.MigratedSQLDB(t)
			ws, crew, lead, agent := fkMissionSeed(t, db)
			ms := fkMission(t, db, "issue-stop", ws, crew, lead, "IN_PROGRESS")
			fkMissionExec(t, db, `INSERT INTO chats(id,agent_id,workspace_id,status) VALUES('chat',?,?,'ACTIVE')`, lead, ws)
			now := time.Now().UTC().Format(time.RFC3339)
			fkMissionExec(t, db, `UPDATE missions SET mission_type='issue',identifier='ENG-7' WHERE id=?`, ms.ID)
			fkMissionExec(t, db, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at) VALUES('execution',?,0,0,'working',?,?,?)`, ms.ID, lead, now, now)
			for i, w := range tc.workers {
				id := "worker-" + string(rune('a'+i))
				fkMissionExec(t, db, `INSERT INTO assignments(id,chat_id,workspace_id,mission_id,assigned_by_id,assigned_to_id,task,status,outcome,issue_execution_id,created_at) VALUES(?,'chat',?,?,?,?,'work',?,NULLIF(?,''),'execution',?)`, id, ws, ms.ID, lead, agent, w.status, w.outcome, now)
				fkMissionExec(t, db, `INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,agent_id,state,generation,attempts,eligible_at,created_at,updated_at) VALUES(?,?,'assignment','assignment',?,?,'cancelled',?,?,?,?,?)`, "work-"+id, ws, id, agent, len(w.attempts), len(w.attempts), now, now, now)
				for n, a := range w.attempts {
					fkMissionExec(t, db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,ended_at,cancel_requested_by,run_result_json) VALUES(?,?,?,?,'host',?,?,?,?,?,NULLIF(?,''))`, id+"-run-"+string(rune('1'+n)), "work-"+id, n+1, a.generation, now, now, now, now, a.by, a.result)
				}
			}

			// Two callbacks and a restart reach the same answer.
			for range 2 {
				if _, err := fkEngine(t, db).checkIssueExecution(t.Context(), ms); err != nil {
					t.Fatal(err)
				}
			}

			var stage, status string
			var tasks, asked int
			if err := db.QueryRow(`SELECT x.stage,m.status,(SELECT COUNT(*) FROM mission_tasks WHERE mission_id=m.id),(SELECT COUNT(*) FROM inbox_items WHERE source_id='issue_review_'||m.id) FROM issue_executions x JOIN missions m ON m.id=x.mission_id WHERE x.id='execution'`).Scan(&stage, &status, &tasks, &asked); err != nil {
				t.Fatal(err)
			}
			if tc.review && (stage != "reviewing" || status != "IN_PROGRESS" || tasks != 1) {
				t.Errorf("no Lead review: stage %s, issue %s, tasks %d", stage, status, tasks)
			}
			if !tc.review && (stage != "needs_human" || status != "REVIEW" || tasks != 0 || asked != 1) {
				t.Errorf("not left to a person: stage %s, issue %s, tasks %d, in the Inbox %d", stage, status, tasks, asked)
			}
		})
	}
}

// Work of the same agent that still waits keeps the issue open. When it is done,
// the earlier stop still leaves the decision to a person.
func TestStoppedIssueWorkWaitsForQueuedWorkFirst(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	ws, crew, lead, agent := fkMissionSeed(t, db)
	ms := fkMission(t, db, "issue-stop", ws, crew, lead, "IN_PROGRESS")
	fkMissionExec(t, db, `INSERT INTO chats(id,agent_id,workspace_id,status) VALUES('chat',?,?,'ACTIVE')`, lead, ws)
	now := time.Now().UTC().Format(time.RFC3339)
	fkMissionExec(t, db, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at) VALUES('execution',?,0,0,'working',?,?,?)`, ms.ID, lead, now, now)
	for id, status := range map[string]string{"stopped": "CANCELLED", "waiting": "QUEUED"} {
		fkMissionExec(t, db, `INSERT INTO assignments(id,chat_id,workspace_id,mission_id,assigned_by_id,assigned_to_id,task,status,issue_execution_id,created_at) VALUES(?,'chat',?,?,?,?,'work',?,'execution',?)`, id, ws, ms.ID, lead, agent, status, now)
		fkMissionExec(t, db, `INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,agent_id,state,generation,eligible_at,created_at,updated_at) VALUES(?,?,'assignment','assignment',?,?,'queued',?,?,?,?)`, "work-"+id, ws, id, agent, map[string]int{"stopped": 1}[id], now, now, now)
	}
	fkMissionExec(t, db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,cancel_requested_by) VALUES('run','work-stopped',1,1,'host',?,?,?,'agent_stop')`, now, now, now)
	stage := func() (stage string) {
		t.Helper()
		if _, err := fkEngine(t, db).checkIssueExecution(t.Context(), ms); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT stage FROM issue_executions`).Scan(&stage); err != nil {
			t.Fatal(err)
		}
		return stage
	}
	if got := stage(); got != "working" {
		t.Errorf("with work still waiting the stage is %s", got)
	}
	fkMissionExec(t, db, `UPDATE assignments SET status='COMPLETED',outcome='SUCCEEDED' WHERE id='waiting'`)
	if got := stage(); got != "needs_human" {
		t.Errorf("after the waiting work the stage is %s", got)
	}
}
