package notifyroute

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/notify"
)

// Text that a manager gets only through the role is on record before it is
// sent. While it cannot be recorded, it waits.
func TestNoticeReadThroughARoleIsRecorded(t *testing.T) {
	c := newNoticeCase(t)
	c.server.up.Store(true)
	item := c.journalEntry(journal.Entry{ID: "run-end", Type: journal.EntryPipelineRunCompleted, Summary: "Pipeline completed", TraceID: "unknown-run",
		Payload: map[string]any{"run_id": "unknown-run", "output_preview": noticeMark}}, notify.CategoryRoutinesCompleted)
	recorded := func() (n int) {
		if err := c.r.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action=? AND user_id='u_manager' AND json_extract(metadata,'$.surface')='notification'`, chataudience.OversightAction).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	c.exec(`CREATE TRIGGER no_oversight BEFORE INSERT ON audit_logs WHEN NEW.action='` + chataudience.OversightAction + `' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	c.route(notify.CategoryRoutinesCompleted, "u_manager", item)
	if status, _ := c.status(); status != StatusPending || c.server.sends.Load() != 0 || recorded() != 0 {
		t.Fatalf("without a record: %q, handed to the sender %d times", status, c.server.sends.Load())
	}
	c.exec(`DROP TRIGGER no_oversight`)
	c.due()
	if _, sent := c.sweep(); sent != 1 || c.server.sends.Load() != 1 || recorded() != 1 {
		t.Errorf("with a record: sent %d, on record %d", sent, recorded())
	}
}
