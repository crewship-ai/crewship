package database

import (
	"database/sql"
	"strings"
	"testing"
)

// seedAssignmentWorkPlannerDB builds a migrated database shaped like a busy
// workspace: most work items are chat turns, a minority belong to
// assignments, and every assignment state is present. It then ANALYZEs, as
// Migrate does on a live instance, so the plans below are the planner's
// production choice rather than an empty-table tie.
func seedAssignmentWorkPlannerDB(t *testing.T) *sql.DB {
	t.Helper()
	db := openMigratedTestDB(t).DB
	// One connection, so foreign_keys=OFF holds for every seed statement. The
	// fixtures name agents and chats that are not worth creating here.
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA foreign_keys=OFF`,
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws1','Work','work')`,
		`WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n < 3000)
INSERT INTO work_items (id, workspace_id, source, source_ref, domain_kind, domain_id, agent_id, class, input_json, state, eligible_at, created_at, updated_at)
SELECT 'w' || n, 'ws1',
  CASE WHEN n % 10 = 0 THEN 'assignment' ELSE 'chat' END,
  'ref' || n,
  CASE WHEN n % 10 = 0 THEN 'assignment' ELSE '' END,
  CASE WHEN n % 10 = 0 THEN 'a' || n ELSE '' END,
  'agent' || (n % 7),
  CASE WHEN n % 10 = 0 THEN 'background' ELSE 'chat' END,
  '{}',
  CASE WHEN n > 2950 THEN 'running' WHEN n % 3 = 0 THEN 'failed' ELSE 'succeeded' END,
  '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z'
FROM c`,
		`WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n < 3000)
INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status, created_at, work_projected_at)
SELECT 'a' || n, 'ws1', 'chat1', 'agent0', 'agent' || (n % 7), 'task',
  CASE WHEN n > 2950 THEN 'RUNNING' WHEN n > 2900 THEN 'QUEUED' ELSE 'COMPLETED' END,
  '2026-01-01 00:00:00',
  CASE WHEN n <= 2900 THEN '2026-01-01 00:00:01' END
FROM c WHERE n % 2 = 0`,
		`PRAGMA foreign_keys=ON`,
		`ANALYZE`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
	return db
}

// Every "does this assignment have a work item" lookup asks by domain_id and
// none says replay_of IS NULL, so the partial unique idx_work_assignment_domain
// cannot serve it. Without a usable index each lookup read every work item of
// the workspace, or scanned the whole table when it named no workspace. These
// run once per assignment, in the claim's live slot count under the writer
// lock and on the legacy pump.
func TestAssignmentWorkLookupsUseDomainIndex(t *testing.T) {
	db := seedAssignmentWorkPlannerDB(t)
	for _, tc := range []struct{ name, query string }{
		{
			// The shape of liveSlotsCTE's assignment branch (internal/work).
			name: "with workspace",
			query: `SELECT COUNT(*) FROM assignments a WHERE a.status='RUNNING' AND NOT EXISTS (
 SELECT 1 FROM work_items w WHERE w.workspace_id=a.workspace_id
 AND w.source='assignment' AND w.domain_kind='assignment' AND w.domain_id=a.id
 AND w.state IN ('starting','running','succeeded','failed','cancelled','expired'))`,
		},
		{
			// The pump, its probe and the RUNNING recovery sweeps.
			name: "without workspace",
			query: `SELECT a.id FROM assignments a WHERE a.status='QUEUED'
 AND NOT EXISTS (SELECT 1 FROM work_items w WHERE w.source='assignment' AND w.domain_kind='assignment' AND w.domain_id=a.id)`,
		},
	} {
		plan := queryPlan(t, db, tc.query)
		if !strings.Contains(plan, "idx_work_items_assignment_domain") {
			t.Errorf("%s: the work item lookup does not use idx_work_items_assignment_domain:\n%s", tc.name, plan)
		}
		for _, line := range strings.Split(plan, "\n") {
			if strings.HasPrefix(line, "SCAN w") {
				t.Errorf("%s: full scan of work_items per assignment:\n%s", tc.name, plan)
			}
		}
	}
}
