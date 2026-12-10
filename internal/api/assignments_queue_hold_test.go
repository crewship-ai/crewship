package api

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/quiesce"
)

// holdInstanceQueue sets the process-wide "queue" hold the way boot loads it
// after `crewship recover`, and returns the func that resumes it. Tests that
// use it must not run in parallel: the holds are process-wide.
func holdInstanceQueue(t *testing.T) (resume func()) {
	t.Helper()
	previous := quiesce.DefaultHolds().List()
	quiesce.DefaultHolds().Replace([]quiesce.Hold{{Key: quiesce.HoldQueue, Reason: "test"}})
	resumed := false
	resume = func() {
		if !resumed {
			resumed = true
			quiesce.DefaultHolds().Replace(previous)
		}
	}
	t.Cleanup(resume)
	return resume
}

// A recovered instance carries a "queue" hold. Stale QUEUED assignments from
// the source must stay QUEUED while it lasts (no claim, no dispatch with the
// source's credentials), and the first sweep after the hold is resumed must
// drain them, so nothing is dropped.
func TestSweepStuckQueued_RespectsInstanceQueueHold(t *testing.T) {
	h, db, _, agentIDs, chatID := stuckSweeperRig(t)
	old := "2026-01-01 00:00:00.000"
	seedQueuedAt(t, db, "a_held_1", chatID, agentIDs[0], agentIDs[0], old)
	seedQueuedAt(t, db, "a_held_2", chatID, agentIDs[0], agentIDs[1], old)

	resume := holdInstanceQueue(t)

	pumped, err := h.SweepStuckQueued(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("SweepStuckQueued under hold: %v", err)
	}
	if pumped != 0 {
		t.Fatalf("pumped under queue hold = %d, want 0", pumped)
	}
	h.WaitDispatches()
	var queued int
	if err := db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE status = 'QUEUED'`).Scan(&queued); err != nil {
		t.Fatalf("count queued: %v", err)
	}
	if queued != 2 {
		t.Fatalf("QUEUED rows under hold = %d, want 2 (nothing may be claimed)", queued)
	}

	resume()

	pumped, err = h.SweepStuckQueued(context.Background(), time.Minute)
	if err != nil {
		t.Fatalf("SweepStuckQueued after resume: %v", err)
	}
	if pumped != 2 {
		t.Fatalf("pumped after resume = %d, want 2", pumped)
	}
	h.WaitDispatches()
	if err := db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE status = 'QUEUED'`).Scan(&queued); err != nil {
		t.Fatalf("count queued after resume: %v", err)
	}
	if queued != 0 {
		t.Errorf("QUEUED rows after resume = %d, want 0", queued)
	}
}

// The completion-path pump (and every other pumpAndDispatch caller) must not
// claim while the hold is set either.
func TestPumpAndDispatch_RespectsInstanceQueueHold(t *testing.T) {
	h, db, crewID, agentIDs, chatID := stuckSweeperRig(t)
	seedQueuedAt(t, db, "a_held_pump", chatID, agentIDs[0], agentIDs[1], "2026-01-01 00:00:00.000")

	holdInstanceQueue(t)

	n, err := h.pumpAndDispatch(context.Background(), crewID)
	if err != nil || n != 0 {
		t.Fatalf("pumpAndDispatch under hold = (%d, %v), want (0, nil)", n, err)
	}
	h.WaitDispatches()
	var status string
	if err := db.QueryRow(`SELECT status FROM assignments WHERE id = 'a_held_pump'`).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "QUEUED" {
		t.Errorf("status under hold = %q, want QUEUED", status)
	}
}
