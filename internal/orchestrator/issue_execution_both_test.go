package orchestrator

import (
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
	workledger "github.com/crewship-ai/crewship/internal/work"
)

// A person stopped one agent on an issue and a restart cut off another. The
// person decides: the issue waits for review, in either order of the two, and no
// work is handed out again.
func TestStoppedAndInterruptedIssueWorkWaitsForAPerson(t *testing.T) {
	for name, tc := range map[string]struct {
		workers []string
		stage   string
		status  string
		asked   int
	}{
		"stopped, then interrupted": {[]string{"stopped", "interrupted"}, "needs_human", "REVIEW", 1},
		"interrupted, then stopped": {[]string{"interrupted", "stopped"}, "needs_human", "REVIEW", 1},
		"only interrupted":          {[]string{"interrupted"}, "failed", "FAILED", 0},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.MigratedSQLDB(t)
			ws, crew, lead, agent := fkMissionSeed(t, db)
			ms := fkMission(t, db, "issue-both", ws, crew, lead, "IN_PROGRESS")
			start := time.Now().UTC()
			now := start.Format(time.RFC3339)
			fkMissionExec(t, db, `INSERT INTO chats(id,agent_id,workspace_id,status) VALUES('chat',?,?,'ACTIVE')`, lead, ws)
			fkMissionExec(t, db, `UPDATE missions SET mission_type='issue',identifier='ENG-7' WHERE id=?`, ms.ID)
			fkMissionExec(t, db, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at) VALUES('execution',?,0,0,'working',?,?,?)`, ms.ID, lead, now, now)
			for i, id := range tc.workers {
				status, by, reason := "CANCELLED", "agent_stop", ""
				if id == "interrupted" {
					status, by, reason = "FAILED", "", workledger.ReasonAssignmentInterrupted
				}
				created := start.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
				fkMissionExec(t, db, `INSERT INTO assignments(id,chat_id,workspace_id,mission_id,assigned_by_id,assigned_to_id,task,status,error_message,issue_execution_id,created_at) VALUES(?,'chat',?,?,?,?,'work',?,NULLIF(?,''),'execution',?)`, id, ws, ms.ID, lead, agent, status, reason, created)
				fkMissionExec(t, db, `INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,agent_id,state,generation,attempts,eligible_at,created_at,updated_at) VALUES(?,?,'assignment','assignment',?,?,?,1,1,?,?,?)`, "work-"+id, ws, id, agent, map[string]string{"CANCELLED": "cancelled", "FAILED": "failed"}[status], now, now, now)
				fkMissionExec(t, db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,ended_at,cancel_requested_by) VALUES(?,?,1,1,'host',?,?,?,?,?)`, "run-"+id, "work-"+id, now, now, now, now, by)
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
			if stage != tc.stage || status != tc.status || tasks != 0 || asked != tc.asked {
				t.Errorf("stage %s, issue %s, tasks %d, in the Inbox %d; want %s, %s, 0, %d", stage, status, tasks, asked, tc.stage, tc.status, tc.asked)
			}
		})
	}
}
