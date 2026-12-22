package api

import (
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A chat session holds no edit lease. After "Edit anyway" its saves wait for
// the worker, which must not save in between them.
func TestSheetRecalculationWaitsForAChatEditor(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	rig.release(t, generation)
	savedInChat := func(at time.Time) {
		t.Helper()
		mustExec(t, rig.db, `DELETE FROM craft_version_ops WHERE page_id='native-page'`)
		mustExec(t, rig.db, `INSERT INTO craft_version_ops(workspace_id,page_id,version,base_version,actor_kind,actor_id,operation_id,engine_pin,calculate,replayable,ops,created_at,chat_id)
			VALUES(?,'native-page',3,2,'human',?,'realtime:3','pin','saved',0,'[]',?,'chat')`, rig.wsID, rig.userID, tsformat.Format(at))
		mustExec(t, rig.db, `UPDATE sheet_recalculations SET updated_at='2026-01-01T00:00:00Z'`)
	}
	rig.result = 44
	calls := rig.calls
	savedInChat(time.Now())
	rig.work(t)
	rig.expect(t, 3, "pending", "")
	if _, _, _, attempts := rig.row(t); attempts != 0 || rig.calls != calls {
		t.Fatalf("%d attempts, %d calculations during editing", attempts, rig.calls-calls)
	}
	// The editor may stay open; quiet is enough.
	savedInChat(time.Now().Add(-2 * time.Minute))
	rig.work(t)
	rig.expect(t, 4, "incomplete", "functions")
}
