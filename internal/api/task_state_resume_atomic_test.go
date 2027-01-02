package api

import (
	"net/http"
	"testing"
)

// Resume used to commit a RESUMING claim on its own and reset the tasks in a
// second transaction; only an in-process defer put the mission back to
// FAILED. When that compensation cannot land (a crash or restart between the
// two commits), the mission was left in RESUMING, which no route accepts.
// The triggers fail the task reset and refuse the RESUMING -> FAILED
// compensation, standing in for a process that died in between.
func TestResume_FailedResetLeavesMissionResumable(t *testing.T) {
	h, db, userID, wsID, crewID, missionID := covTSFixture(t)
	covTSSetMissionStatus(t, db, missionID, "FAILED")
	covTSInsertTask(t, db, "rs-atomic", missionID, "T", "FAILED", 1, "[]")

	execOrFatal(t, db, `CREATE TRIGGER rs_block_task_reset BEFORE UPDATE ON mission_tasks
		BEGIN SELECT RAISE(ABORT, 'reset fails'); END`)
	execOrFatal(t, db, `CREATE TRIGGER rs_block_compensation BEFORE UPDATE ON missions
		WHEN OLD.status = 'RESUMING' AND NEW.status = 'FAILED'
		BEGIN SELECT RAISE(ABORT, 'process gone'); END`)

	req, rr := covTSReq(t, "POST", userID, wsID, crewID, missionID, "OWNER")
	h.Resume(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rr.Code, rr.Body.String())
	}
	if got := covTSMissionStatus(t, db, missionID); got != "FAILED" {
		t.Fatalf("mission status = %q, want FAILED (nothing may commit before the reset does)", got)
	}
}
