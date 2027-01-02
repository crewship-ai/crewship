package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/quiesce"
)

// holdInstanceQueue sets the process-wide "queue" hold as boot loads it after
// `crewship recover` and returns the func that resumes it. Not for parallel
// tests: the holds are process-wide.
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

func assertNoDispatch(t *testing.T, ch <-chan DispatchRequest, within time.Duration) {
	t.Helper()
	select {
	case req := <-ch:
		t.Fatalf("dispatched %+v while the instance queue hold was set", req)
	case <-time.After(within):
	}
}

// A recovered instance boots with the "queue" hold set. The boot re-attach
// must not start mission loops (they would dispatch tasks with the source's
// credentials and run down the mission timeout); once the hold is resumed the
// deferred scan re-attaches the mission and its task is dispatched.
func TestReattachInProgressMissions_RespectsQueueHold(t *testing.T) {
	db := setupTestDB(t)
	db.SetMaxOpenConns(1) // see TestReattachInProgressMissions_TasksProgress
	wsID, crewID, leadID, agentID := seedTestData(t, db)
	missionID := createTestMission(t, db, wsID, crewID, leadID)
	insertTask(t, db, "t1", missionID, &agentID, "Held task", "PENDING", 1, nil)

	prevPoll := queueHoldPoll
	queueHoldPoll = 50 * time.Millisecond
	t.Cleanup(func() { queueHoldPoll = prevPoll })

	engine := newTestEngine(t, db)
	dispatcher := newMockAsyncDispatcher()
	engine.SetDispatcher(dispatcher)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer engine.Shutdown()

	resume := holdInstanceQueue(t)

	if n := engine.ReattachInProgressMissions(ctx); n != 0 {
		t.Fatalf("ReattachInProgressMissions under hold = %d, want 0", n)
	}
	n, deferred := engine.ReattachInProgressMissionsAfterHold(ctx)
	if n != 0 || !deferred {
		t.Fatalf("ReattachInProgressMissionsAfterHold under hold = (%d, %v), want (0, true)", n, deferred)
	}
	engine.mu.Lock()
	_, active := engine.active[missionID]
	engine.mu.Unlock()
	if active {
		t.Fatal("mission loop attached while the queue hold was set")
	}
	// Longer than one mission tick (3s), so an attached loop would have
	// dispatched by now.
	assertNoDispatch(t, dispatcher.ch, 4*time.Second)

	resume()

	req := waitForDispatch(t, dispatcher.ch, 15*time.Second)
	if req.MissionID != missionID {
		t.Errorf("dispatched MissionID = %q, want %q", req.MissionID, missionID)
	}
}

// A mission loop that is already running (started by the API) must not
// dispatch while the hold is set, and must continue on the first tick after
// it is resumed.
func TestMissionLoop_WaitsForQueueHold(t *testing.T) {
	db := setupTestDB(t)
	db.SetMaxOpenConns(1)
	wsID, crewID, leadID, agentID := seedTestData(t, db)
	missionID := createTestMission(t, db, wsID, crewID, leadID)
	insertTask(t, db, "t1", missionID, &agentID, "Held task", "PENDING", 1, nil)

	engine := newTestEngine(t, db)
	dispatcher := newMockAsyncDispatcher()
	engine.SetDispatcher(dispatcher)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer engine.Shutdown()

	resume := holdInstanceQueue(t)
	if err := engine.StartMission(ctx, missionID); err != nil {
		t.Fatalf("StartMission: %v", err)
	}
	assertNoDispatch(t, dispatcher.ch, 4*time.Second)
	var status string
	if err := db.QueryRow(`SELECT status FROM mission_tasks WHERE id = 't1'`).Scan(&status); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	if status != "PENDING" {
		t.Fatalf("task status under hold = %q, want PENDING", status)
	}

	resume()

	req := waitForDispatch(t, dispatcher.ch, 15*time.Second)
	if req.MissionID != missionID {
		t.Errorf("dispatched MissionID = %q, want %q", req.MissionID, missionID)
	}
}
