package work

import (
	"strings"
	"testing"
)

// The legacy assignment branch of live_slots checks each RUNNING assignment
// for a work item, inside the claim under the writer lock. The check must go
// through the assignment domain index, not read every work item of the
// workspace per assignment.
func TestLiveSlotsAssignmentLookupUsesDomainIndex(t *testing.T) {
	_, db, _ := newTestStore(t)
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+liveSlotsCTE+`SELECT COUNT(*) FROM live_slots WHERE workspace_id=?`, "w")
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
	if !strings.Contains(joined, "SEARCH w USING INDEX idx_work_items_assignment_domain") &&
		!strings.Contains(joined, "SEARCH w USING COVERING INDEX idx_work_items_assignment_domain") {
		t.Fatalf("the assignment branch does not look work items up by domain:\n%s", joined)
	}
}
