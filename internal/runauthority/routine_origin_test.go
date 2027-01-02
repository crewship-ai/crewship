package runauthority

import (
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

func captureForTest(t *testing.T, f func() (Origin, error)) Origin {
	t.Helper()
	origin, err := f()
	if err != nil {
		t.Fatal(err)
	}
	return origin
}

// Work handed on from a step of a routine a person started stays theirs: all
// steps of the run share one origin, which outlives the step and ends when the
// person's membership or access does.
func TestRoutineOriginNamesThePersonWhoStartedTheRoutine(t *testing.T) {
	db, _ := authorityFixture(t)
	step := func(run, routine, person string) {
		metadata := map[string]any{"pipeline_run_id": routine}
		if person != "" {
			metadata[StarterKey] = person
		}
		putEntry(t, db, "start-"+run, run, "run.started", "sidecar", map[string]any{"trigger_type": "ROUTINE", "host_admitted": true, "chat_id": "chat", "metadata": metadata})
	}
	capture := func(run string) (Origin, error) {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		origin, err := CaptureOrigin(t.Context(), tx, run, "agent", "ws")
		if err != nil {
			return origin, err
		}
		return origin, tx.Commit()
	}
	step("one", "routine", "human")
	step("two", "routine", "human")
	step("other", "another-routine", "human")
	step("scheduled", "fire", "")
	first := captureForTest(t, func() (Origin, error) { return capture("one") })
	if first.ID == "" || first.HumanAuthority == nil || first.HumanAuthority.Kind != "web_routine" || first.HumanAuthority.UserID != "human" || first.ChatID != "" {
		t.Fatalf("origin %+v", first)
	}
	if second := captureForTest(t, func() (Origin, error) { return capture("two") }); second.ID != first.ID {
		t.Errorf("steps of one run have origins %q and %q", first.ID, second.ID)
	}
	if other := captureForTest(t, func() (Origin, error) { return capture("other") }); other.ID == first.ID {
		t.Error("two runs share an origin")
	}
	if none := captureForTest(t, func() (Origin, error) { return capture("scheduled") }); none.ID != "" {
		t.Errorf("a schedule's fire got origin %+v", none)
	}
	putEntry(t, db, "end-one", "one", "run.completed", "sidecar", map[string]any{})
	got, err := ValidateOrigin(t.Context(), db, first.ID, "agent", "ws")
	if err != nil || got.HumanAuthority == nil || got.HumanAuthority.UserID != "human" {
		t.Fatalf("after the step ended: %+v %v", got, err)
	}
	if _, err := ValidateOrigin(t.Context(), db, first.ID, "agent", "foreign"); err == nil {
		t.Error("origin accepted in another workspace")
	}
	stale := func(name, change, undo string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), change, args...); err != nil {
			t.Fatal(err)
		}
		if _, err := ValidateOrigin(t.Context(), db, first.ID, "agent", "ws"); !errors.Is(err, ErrRequesterStale) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := capture("two"); !errors.Is(err, ErrRequesterStale) {
			t.Errorf("%s, handing on more work: %v", name, err)
		}
		if undo != "" {
			if _, err := db.ExecContext(t.Context(), undo); err != nil {
				t.Fatal(err)
			}
		}
	}
	stale("suspended", `UPDATE users SET suspended_at='2026-12-22T08:00:00Z' WHERE id='human'`, `UPDATE users SET suspended_at=NULL WHERE id='human'`)
	stale("access revoked", `UPDATE users SET access_revoked_at=? WHERE id='human'`, `UPDATE users SET access_revoked_at=NULL WHERE id='human'`, tsformat.Format(time.Now().Add(time.Minute)))
	stale("left", `DELETE FROM workspace_members WHERE id='member'`, "")
}
