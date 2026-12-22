package api

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/sheetresults"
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

func TestSheetRecalculationTakesTurnsBetweenWorkspaces(t *testing.T) {
	rig := newRecalculationRig(t)
	mustExec(t, rig.db, `INSERT INTO workspaces(id,name,slug) VALUES('turn-a','A','turn-a'),('turn-b','B','turn-b')`)
	mustExec(t, rig.db, `CREATE TABLE turns(workspace_id TEXT)`)
	mustExec(t, rig.db, `CREATE TRIGGER turns_taken AFTER UPDATE ON sheet_recalculations WHEN NEW.state='failed' BEGIN INSERT INTO turns VALUES(NEW.workspace_id); END`)
	for i, workspace := range []string{"turn-a", "turn-a", "turn-a", "turn-b", "turn-b"} {
		id := "turn-" + string(rune('0'+i))
		mustExec(t, rig.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,'Sheet',?,'{}')`, id, workspace, id, rig.userID)
		// Tried three times already, so the worker closes each at once.
		at := "2026-01-01T00:00:0" + string(rune('0'+i)) + "Z"
		mustExec(t, rig.db, `INSERT INTO sheet_recalculations(page_id,workspace_id,source_sha256,attempts,created_at,updated_at) VALUES(?,?,?,3,?,?)`, id, workspace, craftContentHash([]byte(id))[len("sha256:"):], at, at)
	}
	rig.work(t)
	rows, err := rig.db.Query(`SELECT workspace_id FROM turns ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var workspace string
		if err := rows.Scan(&workspace); err != nil {
			t.Fatal(err)
		}
		got = append(got, workspace)
	}
	if want := []string{"turn-a", "turn-b", "turn-a", "turn-b", "turn-a"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// What one engine could not do, the next one may.
func TestSheetRecalculationTriesAgainAfterAnUpgrade(t *testing.T) {
	sweep := func(t *testing.T, rig *recalculationRig) {
		t.Helper()
		if err := rig.p.sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	upgrade := func(rig *recalculationRig) {
		profile := rig.d.profiles["gridcraft"]
		profile.CLISHA256 += "f"
		rig.d.profiles["gridcraft"] = profile
	}
	t.Run("unknown function", func(t *testing.T) {
		rig := newUnknownRig(t)
		if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
			t.Fatal(code)
		}
		calls := rig.calls
		sweep(t, rig.recalculationRig)
		rig.expect(t, 2, "incomplete", "functions")
		upgrade(rig.recalculationRig)
		sweep(t, rig.recalculationRig)
		rig.expect(t, 2, "pending", sheetAsked)
		if got := rig.state(t); !got.CanEdit || !got.Confirmed {
			t.Fatalf("the person's decision was lost: %+v", got)
		}
		rig.work(t) // still unknown
		rig.expect(t, 2, "incomplete", "functions")
		sweep(t, rig.recalculationRig)
		rig.expect(t, 2, "incomplete", "functions")
		if rig.calls != calls+1 {
			t.Fatalf("%d calculations, want 1", rig.calls-calls)
		}
		rig.unknown = ""
		upgrade(rig.recalculationRig)
		sweep(t, rig.recalculationRig)
		rig.work(t)
		rig.expect(t, 3, "current", "")
	})
	for _, reason := range []string{"unreadable", "invalid"} {
		t.Run(reason, func(t *testing.T) {
			rig := newRecalculationRig(t)
			rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
			rig.p.request(rig.scope)
			rig.during = func(context.Context) error {
				if reason == "invalid" {
					return errSheetRecalculationInvalid
				}
				return sheetresults.ErrUnreadable
			}
			rig.work(t)
			rig.expect(t, 1, "failed", reason)
			rig.during = nil
			sweep(t, rig)
			rig.work(t)
			rig.expect(t, 1, "failed", reason)
			upgrade(rig)
			sweep(t, rig)
			rig.work(t)
			rig.expect(t, 2, "current", "")
		})
	}
	t.Run("failed for another reason", func(t *testing.T) {
		rig := newRecalculationRig(t)
		rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
		rig.p.request(rig.scope)
		rig.during = func(context.Context) error { return artifacts.ErrStorageQuota }
		rig.work(t)
		upgrade(rig)
		sweep(t, rig)
		rig.expect(t, 1, "failed", "storage")
	})
}
