package orchestrator

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	workledger "github.com/crewship-ai/crewship/internal/work"
)

func executionFixture(t *testing.T) (*MissionEngine, *missionState, *sql.DB) {
	t.Helper()
	db := covMissionDB(t)
	covSeed(t, db)
	ms := covMission(t, db, "issue", "IN_PROGRESS")
	mustExec(t, db, `DROP TABLE issue_executions;
 CREATE TABLE issue_executions(id TEXT PRIMARY KEY,mission_id TEXT,work_revision INTEGER,brief_revision INTEGER,attempt INTEGER DEFAULT 0,stage TEXT,reviewer_agent_id TEXT,review_task_id TEXT,review_note TEXT,verdict TEXT,routine_run_id TEXT,created_at TEXT,updated_at TEXT);
 CREATE UNIQUE INDEX active_execution ON issue_executions(mission_id) WHERE stage IN ('working','reviewing');
 CREATE TABLE issue_work(mission_id TEXT PRIMARY KEY,revision INTEGER,brief_revision INTEGER,mode TEXT,client_review_required INTEGER);
 INSERT INTO issue_work VALUES('issue',0,0,'agent',0);
 INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at) VALUES('execution','issue',0,0,'working','agent-lead','2026-09-08');
 INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,status,outcome,result_summary,issue_execution_id,created_at)
 VALUES('worker','ws-1','issue','agent-lead','agent-worker','COMPLETED','SUCCEEDED','Verified output','execution','2026-09-08');`)
	return newLifecycleEngine(t, db), ms, db
}
func finishReview(t *testing.T, db *sql.DB, verdict, outcome string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,status,outcome,result_summary,issue_execution_id,created_at)
 VALUES('review','ws-1','issue','agent-lead','agent-lead','COMPLETED',?,?,'execution','2026-09-09')`, outcome, "---HANDOFF---\nsummary: Verified the output; fix the missing assertion\nconfidence: high\noutcome: "+outcome+"\nreview: "+verdict+"\nreview_target: bob\n---END HANDOFF---")
	mustExec(t, db, `UPDATE mission_tasks SET assignment_id='review',status='COMPLETED' WHERE id=(SELECT review_task_id FROM issue_executions WHERE id='execution')`)
}
func TestIssueExecutionReviewSurvivesRestartAndRequiresVerdict(t *testing.T) {
	e, ms, db := executionFixture(t)
	for i := 0; i < 2; i++ {
		if _, err := e.checkIssueExecution(context.Background(), ms); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	db.QueryRow(`SELECT COUNT(*) FROM mission_tasks`).Scan(&count)
	if count != 1 {
		t.Fatalf("duplicate review tasks: %d", count)
	}
	finishReview(t, db, "approve", OutcomeSucceeded)
	// A fresh engine has no planning state; the durable review still completes.
	e = newLifecycleEngine(t, db)
	if _, err := e.checkIssueExecution(context.Background(), ms); err != nil {
		t.Fatal(err)
	}
	var status string
	db.QueryRow(`SELECT status FROM missions WHERE id='issue'`).Scan(&status)
	if status != "DONE" {
		t.Fatalf("status %s", status)
	}
}
func TestIssueExecutionChangesCreateNewWorkAndKeepHistory(t *testing.T) {
	e, ms, db := executionFixture(t)
	if _, err := e.checkIssueExecution(context.Background(), ms); err != nil {
		t.Fatal(err)
	}
	finishReview(t, db, "request_changes", OutcomeSucceeded)
	if _, err := e.checkIssueExecution(context.Background(), ms); err != nil {
		t.Fatal(err)
	}
	var stage, note string
	db.QueryRow(`SELECT stage FROM issue_executions WHERE id='execution'`).Scan(&stage)
	if stage != "changes_requested" {
		t.Fatal(stage)
	}
	db.QueryRow(`SELECT description FROM mission_tasks WHERE status='PENDING'`).Scan(&note)
	if !strings.Contains(note, "missing assertion") {
		t.Fatalf("correction did not receive review: %s", note)
	}
	var old int
	db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE id IN ('worker','review') AND status='COMPLETED'`).Scan(&old)
	if old != 2 {
		t.Fatal("history lost")
	}
}
func TestIssueExecutionRejectsMissingOutcomeAndStaleApproval(t *testing.T) {
	for _, kind := range []string{"missing outcome", "stale brief", "failed worker"} {
		t.Run(kind, func(t *testing.T) {
			e, ms, db := executionFixture(t)
			if _, err := e.checkIssueExecution(context.Background(), ms); err != nil {
				t.Fatal(err)
			}
			outcome := OutcomeSucceeded
			if kind == "missing outcome" {
				outcome = OutcomeFailed
			}
			finishReview(t, db, "approve", outcome)
			if kind == "stale brief" {
				mustExec(t, db, `UPDATE issue_work SET brief_revision=1`)
			}
			if kind == "failed worker" {
				mustExec(t, db, `UPDATE assignments SET outcome='FAILED' WHERE id='worker'`)
			}
			if _, err := e.checkIssueExecution(context.Background(), ms); err != nil {
				t.Fatal(err)
			}
			var status string
			db.QueryRow(`SELECT status FROM missions WHERE id='issue'`).Scan(&status)
			if status == "DONE" {
				t.Fatal("invalid evidence accepted")
			}
		})
	}
}

func TestIssueExecutionInReviewContinuesToHumanAcceptance(t *testing.T) {
	e, ms, db := executionFixture(t)
	mustExec(t, db, `DELETE FROM issue_work WHERE mission_id='issue';
		UPDATE missions SET status='REVIEW' WHERE id='issue'`)
	if _, err := e.checkIssueExecution(t.Context(), ms); err != nil {
		t.Fatal(err)
	}
	var stage string
	if err := db.QueryRow(`SELECT stage FROM issue_executions WHERE id='execution'`).Scan(&stage); err != nil || stage != "reviewing" {
		t.Fatalf("execution stage=%q err=%v", stage, err)
	}
	finishReview(t, db, "approve", OutcomeSucceeded)
	if stop := e.missionTick(t.Context(), ms); stop {
		t.Fatal("active review execution stopped before settlement")
	}
	var status string
	if err := db.QueryRow(`SELECT m.status,x.stage FROM missions m JOIN issue_executions x ON x.mission_id=m.id WHERE x.id='execution'`).Scan(&status, &stage); err != nil || status != "REVIEW" || stage != "accepted" {
		t.Fatalf("status=%q stage=%q err=%v", status, stage, err)
	}
	if stop := e.missionTick(t.Context(), ms); !stop {
		t.Fatal("mission loop kept running after lead review settled")
	}
}

func TestIssueExecutionDeadlineOnlyClosesActiveReview(t *testing.T) {
	for _, stage := range []string{"working", "accepted"} {
		t.Run(stage, func(t *testing.T) {
			e, ms, db := executionFixture(t)
			mustExec(t, db, `UPDATE missions SET status='REVIEW' WHERE id='issue'`)
			mustExec(t, db, `UPDATE issue_executions SET stage=? WHERE id='execution'`, stage)
			if err := e.finalizeMission(t.Context(), ms, "FAILED", "mission_timeout"); err != nil {
				t.Fatal(err)
			}
			want := "REVIEW"
			if stage == "working" {
				want = "FAILED"
			}
			var status string
			if err := db.QueryRow(`SELECT status FROM missions WHERE id='issue'`).Scan(&status); err != nil || status != want {
				t.Fatalf("status=%q want %q err=%v", status, want, err)
			}
		})
	}
}

func TestIssueExecutionTaskApprovalContinuesInReview(t *testing.T) {
	e, _, db := executionFixture(t)
	mustExec(t, db, `UPDATE missions SET status='REVIEW' WHERE id='issue'`)
	mustExec(t, db, `INSERT INTO mission_tasks(id,mission_id,status,issue_execution_id) VALUES
		('linked','issue','AWAITING_APPROVAL','execution'),('unlinked','issue','AWAITING_APPROVAL',NULL)`)
	if err := e.ApproveTask(t.Context(), "linked", "operator", true, "reviewed"); err != nil {
		t.Fatal(err)
	}
	if err := e.ApproveTask(t.Context(), "unlinked", "operator", true, "reviewed"); err == nil {
		t.Fatal("approved unrelated task in client review")
	}
}

// One agent was cut off by a restart while another went on. Once that one has
// finished too, nobody hands the interrupted work out again but a person.
func TestIssueExecutionNeverRepeatsInterruptedWork(t *testing.T) {
	count := func(t *testing.T, db *sql.DB, query string) (n int) {
		t.Helper()
		if err := db.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	check := func(t *testing.T, e *MissionEngine, ms *missionState) {
		t.Helper()
		for range 2 {
			if _, err := e.checkIssueExecution(t.Context(), ms); err != nil {
				t.Fatal(err)
			}
		}
	}
	interrupt := func(t *testing.T, db *sql.DB) {
		t.Helper()
		res, err := db.Exec(`UPDATE assignments SET status='FAILED',outcome='FAILED',error_message=? WHERE id=(SELECT id FROM assignments ORDER BY created_at,id LIMIT 1)`, workledger.ReasonAssignmentInterrupted)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("interrupted %d assignments", n)
		}
	}
	t.Run("a failure of the agent goes to the lead", func(t *testing.T) {
		e, ms, db := executionFixture(t)
		interrupt(t, db)
		mustExec(t, db, `UPDATE assignments SET error_message='exit status 1' WHERE status='FAILED'`)
		check(t, e, ms)
		if count(t, db, `SELECT count(*) FROM mission_tasks WHERE title LIKE 'Lead review:%'`) != 1 || count(t, db, `SELECT count(*) FROM missions WHERE status='IN_PROGRESS'`) != 1 {
			t.Error("the lead does not review the failed work")
		}
	})
	t.Run("before the review", func(t *testing.T) {
		e, ms, db := executionFixture(t)
		interrupt(t, db)
		// The other agent still works: the round waits for it.
		mustExec(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,status,result_summary,issue_execution_id,created_at)
			VALUES('zz-other','ws-1','issue','agent-lead','agent-lead','RUNNING','','execution','2026-09-09')`)
		tasks := count(t, db, `SELECT count(*) FROM mission_tasks`)
		e.missionTick(t.Context(), ms)
		if count(t, db, `SELECT count(*) FROM missions WHERE status='IN_PROGRESS'`) != 1 {
			t.Fatal("the round did not wait for the other agent")
		}
		mustExec(t, db, `UPDATE assignments SET status='COMPLETED',outcome='SUCCEEDED' WHERE id='zz-other'`)
		for range 3 {
			e.missionTick(t.Context(), ms)
		}
		if count(t, db, `SELECT count(*) FROM mission_tasks`) != tasks || count(t, db, `SELECT count(*) FROM missions WHERE status='FAILED'`) != 1 || count(t, db, `SELECT count(*) FROM issue_executions WHERE stage='failed'`) != 1 {
			t.Error("the interrupted round went on")
		}
	})
	t.Run("during the review", func(t *testing.T) {
		e, ms, db := executionFixture(t)
		check(t, e, ms)
		interrupt(t, db)
		finishReview(t, db, "request_changes", OutcomeSucceeded)
		tasks := count(t, db, `SELECT count(*) FROM mission_tasks`)
		check(t, e, ms)
		if count(t, db, `SELECT count(*) FROM mission_tasks`) != tasks || count(t, db, `SELECT count(*) FROM issue_executions`) != 1 || count(t, db, `SELECT count(*) FROM missions WHERE status='REVIEW'`) != 1 {
			t.Error("the interrupted work was handed out again")
		}
	})
}
