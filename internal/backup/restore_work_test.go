package backup_test

import (
	"slices"
	"strconv"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A backup made while work was under way does not start that work where it is
// restored. What waits for a person still waits for them.
func TestRestoreContinuesNoWork(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`,
		`INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('worker','c_alpha','ws_e2e_1','Worker','worker')`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('routine','ws_e2e_1','routine','Routine','{}','hash')`,
		`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,triggered_via) VALUES
			('r-running','ws_e2e_1','routine','routine','running','run','2026-01-01T00:00:00Z','manual'),
			('r-event','ws_e2e_1','routine','routine','waiting','run','2026-01-01T00:00:00Z','manual'),
			('r-asks','ws_e2e_1','routine','routine','waiting','run','2026-01-01T00:00:00Z','manual'),
			('r-done','ws_e2e_1','routine','routine','completed','run','2026-01-01T00:00:00Z','manual')`,
		`INSERT INTO pipeline_waitpoints(token,workspace_id,pipeline_run_id,step_id,kind,timeout_at) VALUES
			('w-event','ws_e2e_1','r-event','s','event','2099-01-01T00:00:00Z'),('w-asks','ws_e2e_1','r-asks','s','approval','2099-01-01T00:00:00Z')`,
		`INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,status,fire_at) VALUES
			('p-waits','ws_e2e_1','routine','routine','pending','2026-01-01T00:00:00Z'),('p-old','ws_e2e_1','routine','routine','expired','2026-01-01T00:00:00Z')`,
		`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,mission_type) VALUES
			('mi-runs','ws_e2e_1','c_alpha','worker','t1','Runs','IN_PROGRESS','orchestration'),
			('mi-person','ws_e2e_1','c_alpha','worker','t2','Person','IN_PROGRESS','issue'),
			('mi-later','ws_e2e_1','c_alpha','worker','t3','Later','TODO','issue')`,
		`UPDATE issue_work SET mode='human', worker_user_id='u_admin' WHERE mission_id='mi-person'`,
		`INSERT INTO mission_comments(id,mission_id,author_type,author_id,body) VALUES('note','mi-later','user','u_admin','Written before')`,
		`INSERT INTO mission_tasks(id,mission_id,title,status) VALUES('mt','mi-runs','Step','IN_PROGRESS')`,
		`INSERT INTO chats(id,agent_id,workspace_id,created_by) VALUES('talk','worker','ws_e2e_1','u_admin')`,
		`INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES('as','ws_e2e_1','talk','worker','worker','Work','QUEUED')`,
	)
	created := memberBackup(t, db, ws)
	target := openMigratedDB(t)
	result := restoreMembers(t, target, backup.RestoreOptions{Path: created.Path})
	for _, short := range result.RowsInsertedShortfalls {
		if short.Table == "mission_comments" {
			t.Errorf("the restore's own note is reported as a difference: %+v", short)
		}
	}
	got := rightsList(t, target, `SELECT id||' '||status FROM pipeline_runs UNION ALL SELECT id||' '||status FROM pending_runs
		UNION ALL SELECT id||' '||status FROM missions UNION ALL SELECT id||' '||status FROM mission_tasks
		UNION ALL SELECT id||' '||status FROM assignments UNION ALL SELECT pipeline_run_id||' waits '||status FROM pipeline_waitpoints ORDER BY 1`)
	want := []string{
		"as FAILED", "mi-later TODO", "mi-person IN_PROGRESS", "mi-runs FAILED", "mt FAILED", "p-old expired", "p-waits cancelled",
		"r-asks waiting", "r-asks waits pending", "r-done completed", "r-event interrupted", "r-event waits cancelled", "r-running interrupted",
	}
	if !slices.Equal(got, want) {
		t.Errorf("after the restore\n%q, want\n%q", got, want)
	}
	if result.WorkEnded != 5 {
		t.Errorf("%d pieces of work reported as ended, want 5", result.WorkEnded)
	}

	// The reason is where a person looks for it.
	for query, want := range map[string]int{
		`SELECT count(*) FROM mission_comments WHERE mission_id='mi-runs' AND body LIKE 'Restored from a backup%'`:                                                 1,
		`SELECT count(*) FROM pipeline_runs WHERE error_message LIKE 'Restored from a backup%'`:                                                                    2,
		`SELECT count(*) FROM pending_runs WHERE last_error LIKE 'Restored from a backup%'`:                                                                        1,
		`SELECT (SELECT count(*) FROM assignments WHERE error_message LIKE 'Restored%')+(SELECT count(*) FROM mission_tasks WHERE error_message LIKE 'Restored%')`: 2,
	} {
		if got := rightsList(t, target, `SELECT (`+query+`)||''`); !slices.Equal(got, []string{strconv.Itoa(want)}) {
			t.Errorf("%s: %q, want %d", query, got, want)
		}
	}

	// Here the work is still under way, and a plain restore leaves it alone.
	again := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path})
	if got := rightsList(t, db, `SELECT status FROM pipeline_runs WHERE id='r-running'`); !slices.Equal(got, []string{"running"}) || again.WorkEnded != 0 ||
		len(rightsList(t, db, `SELECT id FROM mission_comments`)) != 1 {
		t.Errorf("work of today is %q, %d reported as ended", got, again.WorkEnded)
	}
}
