package api

import (
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

// Once the hold on routines is lifted, a restored database creates no recurring
// issue again that was created after the snapshot.
func TestRestoredSnapshotRepeatsNoRecurringIssue(t *testing.T) {
	for _, hold := range []string{quiesce.HoldRoutines, quiesce.HoldAll} {
		t.Run(hold, func(t *testing.T) {
			h, _, wsID, crewID := covRIFixture(t)
			seedAgentRow(t, h.db, "lead-1", wsID, crewID, "Lead", "lead-1", "LEAD")
			seedRecurringDue(t, h, "ran", wsID, crewID, "0 0 * * *")
			seedRecurringDue(t, h, "missed", wsID, crewID, "0 0 * * *")
			seedRecurringDue(t, h, "future", wsID, crewID, "0 0 * * *")
			for _, id := range []string{"description", "priority", "labels_json", "cron_expression", "created_by", "reserved", "west", "east"} {
				seedRecurringDue(t, h, id, wsID, crewID, "0 0 * * *")
			}
			execOrFatal(t, h.db, `UPDATE recurring_issues SET title=id`)
			// In one hour, and an hour ago, written so that the text says the opposite.
			write := func(id string, at time.Time, hours int) {
				execOrFatal(t, h.db, `UPDATE recurring_issues SET next_run=? WHERE id=?`, at.In(time.FixedZone("", hours*3600)).Format(time.RFC3339), id)
			}
			write("west", time.Now().Add(time.Hour), -5)
			write("east", time.Now().Add(-time.Hour), 5)
			// The server stopped between the reservation and the issue.
			key := pipeline.ScheduledFireIdempotencyKey("recurring_issue", "reserved", "2020-01-01T00:00:00Z")
			if _, isNew, err := pipeline.NewIdempotencyStore(h.db).LookupOrReserve(t.Context(), wsID, key, "reserved", "reserved", 0); err != nil || !isNew {
				t.Fatal(isNew, err)
			}
			execOrFatal(t, h.db, `UPDATE recurring_issues SET next_run='2099-01-01T00:00:00Z' WHERE id='future'`)
			var path string
			if err := h.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
			// A client sent a run of a routine with a key of its own.
			if _, isNew, err := pipeline.NewIdempotencyStore(h.db).LookupOrReserve(t.Context(), wsID, "recurring_issue-export", "first", "routine", 0); err != nil || !isNew {
				t.Fatal(isNew, err)
			}
			execOrFatal(t, h.db, `VACUUM INTO '`+strings.ReplaceAll(snapshot, "'", "''")+`'`)
			execOrFatal(t, h.db, `UPDATE recurring_issues SET enabled=0 WHERE id!='ran'`) // today's server did not get to it
			NewRecurringIssueDispatcher(h.db, nil, newTestLogger()).tick(t.Context())
			execOrFatal(t, h.db, `UPDATE recurring_issues SET enabled=1`)
			for column, value := range map[string]string{"description": "'changed'", "priority": "'low'", "labels_json": `'["a"]'`, "cron_expression": "'0 1 * * *'", "created_by": "'somebody'"} {
				execOrFatal(t, h.db, `UPDATE recurring_issues SET `+column+`=`+value+` WHERE id='`+column+`'`)
			}
			var next string
			if err := h.db.QueryRow(`SELECT next_run FROM recurring_issues WHERE id='ran' AND run_count=1`).Scan(&next); err != nil {
				t.Fatal(err)
			}
			execOrFatal(t, h.db, `INSERT INTO instance_holds(key,reason) VALUES(?,'by hand')`, hold)
			if err := h.db.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreSnapshotReport(path, snapshot); err != nil {
				t.Fatal(err)
			}
			restored, err := database.Open("file:" + path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = restored.Close() })
			if run, isNew, err := pipeline.NewIdempotencyStore(restored.DB).LookupOrReserve(t.Context(), wsID, "recurring_issue-export", "second", "routine", 0); err != nil || isNew || run != "first" {
				t.Fatalf("the second delivery got run %q, new %v: %v", run, isNew, err)
			}

			previous := quiesce.DefaultHolds().List()
			t.Cleanup(func() { quiesce.DefaultHolds().Replace(previous) })
			quiesce.DefaultHolds().Replace([]quiesce.Hold{{Key: hold}})
			d := NewRecurringIssueDispatcher(restored.DB, nil, newTestLogger())
			d.SetLeaderGate(quiesce.SchedulerGate(nil))
			created := func() string {
				t.Helper()
				var list string
				if err := restored.QueryRow(`SELECT COALESCE(group_concat(title,' '),'') FROM (SELECT title FROM missions WHERE authored_via='recurring' ORDER BY title)`).Scan(&list); err != nil {
					t.Fatal(err)
				}
				return list
			}
			d.tick(t.Context())
			if got := created(); got != "" {
				t.Fatalf("on hold created %s", got)
			}
			quiesce.DefaultHolds().Replace(nil)
			d.tick(t.Context())
			d.tick(t.Context())
			NewRecurringIssueDispatcher(restored.DB, nil, newTestLogger()).tick(t.Context()) // as after another start
			if got := created(); got != "east missed reserved" {
				t.Fatalf("after the hold created %q, want only the issues that were missed", got)
			}
			// Switched on again, a changed one waits for its next time.
			if _, err := restored.Exec(`UPDATE recurring_issues SET enabled=1`); err != nil {
				t.Fatal(err)
			}
			d.tick(t.Context())
			if got := created(); got != "east missed reserved" {
				t.Fatalf("switched on again created %q", got)
			}
			var kept string
			if err := restored.QueryRow(`SELECT next_run FROM recurring_issues WHERE id='ran'`).Scan(&kept); err != nil || kept != next {
				t.Fatalf("next time %q, want today's %q: %v", kept, next, err)
			}
			if at, err := time.Parse(time.RFC3339Nano, kept); err != nil || !at.After(time.Now()) {
				t.Fatalf("next time %q is not in the future: %v", kept, err)
			}
		})
	}
}
