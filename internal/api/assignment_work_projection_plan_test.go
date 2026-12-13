package api

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// The projection flush runs on every dispatcher pass, idle or not. On a
// workspace whose work history is mostly chat turns, both of its queries must
// start from the short assignment indexes and probe work items by domain, not
// scan work_items on every pass.
func TestAssignmentProjectionFlushAvoidsWorkHistoryScan(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	// One connection, so foreign_keys=OFF holds for every seed statement.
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
INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status, created_at, work_projected_at, cancel_requested_at)
SELECT 'a' || n, 'ws1', 'chat1', 'agent0', 'agent' || (n % 7), 'task',
  CASE WHEN n > 2950 THEN 'RUNNING' WHEN n > 2900 THEN 'QUEUED' ELSE 'COMPLETED' END,
  '2026-01-01 00:00:00',
  CASE WHEN n <= 2900 THEN '2026-01-01T00:00:01.000Z' END,
  CASE WHEN n = 2990 THEN '2026-01-01T00:00:02.000Z' END
FROM c WHERE n % 2 = 0`,
		`PRAGMA foreign_keys=ON`,
		`ANALYZE`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
	for _, tc := range []struct{ name, query, driver string }{
		{"cancellation", assignmentCancelPendingQuery, "idx_assignment_cancel_requested"},
		{"projection", assignmentUnprojectedQuery, "idx_assignments_work_unprojected"},
	} {
		rows, err := db.Query("EXPLAIN QUERY PLAN " + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "\n")
		for _, want := range []string{tc.driver, "idx_work_items_assignment_domain"} {
			if !strings.Contains(joined, want) {
				t.Errorf("%s: plan does not use %s:\n%s", tc.name, want, joined)
			}
		}
		for _, line := range plan {
			if strings.HasPrefix(line, "SCAN w") || strings.Contains(line, "TEMP B-TREE") {
				t.Errorf("%s: flush reads the whole work history or sorts it:\n%s", tc.name, joined)
			}
		}
	}
}
