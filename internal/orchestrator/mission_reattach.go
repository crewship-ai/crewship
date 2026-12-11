package orchestrator

// Boot-time mission recovery. runMissionLoop is an in-memory goroutine that
// only ever starts from StartMission, and StartMission is only called by API
// handlers — so a server restart leaves every IN_PROGRESS mission with no
// driver, permanently stuck. ReattachInProgressMissions is the boot-time
// scan (called from the server lifecycle, after orphaned-run recovery) that
// finds those missions and re-attaches an orchestration loop to each.
//
// Recovery of stranded *task* state is intentionally left to the loop
// itself: ResolveReadyTasks already self-heals BLOCKED tasks whose
// dependencies completed, and scheduleTask's PENDING→IN_PROGRESS
// compare-and-swap makes re-dispatch race-safe.

import (
	"context"
	"time"

	"github.com/crewship-ai/crewship/internal/quiesce"
)

// queueHeld reports whether the instance "queue" hold (set by `crewship
// recover`, cleared by `holds resume queue`) is in force. While it is, no
// mission may dispatch agent work: a recovered instance must not spend the
// source's provider credentials before an administrator has looked at it.
// A variable so tests can swap it without touching the process-wide holds.
var queueHeld = func() bool { return quiesce.DefaultHolds().Held(quiesce.HoldQueue) }

// queueHoldPoll is how often a deferred boot scan re-checks the hold. The
// check is an in-memory map read, so a short interval costs nothing and
// keeps the delay after `holds resume queue` small.
var queueHoldPoll = 5 * time.Second

// ReattachInProgressMissions scans the missions table for rows stuck in
// IN_PROGRESS without a live orchestration loop and re-attaches one to each
// via StartMission. It returns the number of missions re-attached.
//
// Best-effort per mission: a mission that fails to start (e.g. its crew row
// was deleted underneath it) is logged and skipped so one bad row cannot
// strand the rest of the fleet. Missions already in the active map are
// skipped — StartMission is idempotent anyway, but skipping keeps the
// returned count honest.
//
// While the instance queue hold is set it re-attaches nothing and returns 0:
// a re-attached loop would dispatch tasks, and its two-hour mission timeout
// would run down while the hold lasts. Use ReattachInProgressMissionsAfterHold
// at boot so the scan runs once the hold is resumed.
func (e *MissionEngine) ReattachInProgressMissions(ctx context.Context) int {
	if queueHeld() {
		e.logger.Warn("mission re-attach skipped: the instance queue hold is set")
		return 0
	}
	rows, err := e.db.QueryContext(ctx,
		`SELECT id FROM missions m WHERE status='IN_PROGRESS' OR
		 (status='REVIEW' AND EXISTS(SELECT 1 FROM issue_executions x
		  WHERE x.mission_id=m.id AND x.stage IN ('working','reviewing')))
		 ORDER BY created_at ASC`)
	if err != nil {
		e.logger.Error("mission re-attach: scan IN_PROGRESS missions", "error", err)
		return 0
	}
	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			e.logger.Error("mission re-attach: scan row", "error", scanErr)
			continue
		}
		ids = append(ids, id)
	}
	iterErr := rows.Err()
	_ = rows.Close()
	if iterErr != nil {
		e.logger.Error("mission re-attach: iterate missions", "error", iterErr)
	}

	reattached := 0
	for _, id := range ids {
		e.mu.Lock()
		_, alreadyActive := e.active[id]
		stopping := e.stopping
		e.mu.Unlock()
		if stopping {
			return reattached
		}
		if alreadyActive {
			continue
		}
		if err := e.StartMission(ctx, id); err != nil {
			e.logger.Error("mission re-attach: start failed", "mission_id", id, "error", err)
			continue
		}
		e.logger.Info("re-attached orchestration loop to IN_PROGRESS mission", "mission_id", id)
		reattached++
	}
	return reattached
}

// ReattachInProgressMissionsAfterHold is the boot entry point. Without a
// queue hold it re-attaches immediately and returns the count. With the hold
// set it returns (0, true) and re-runs the scan in the background as soon as
// the hold is resumed, so the held missions continue instead of being
// dropped. The background wait ends with ctx or engine shutdown.
func (e *MissionEngine) ReattachInProgressMissionsAfterHold(ctx context.Context) (reattached int, deferred bool) {
	if !queueHeld() {
		return e.ReattachInProgressMissions(ctx), false
	}
	e.logger.Warn("mission re-attach deferred: the instance queue hold is set; " +
		"in-progress missions continue after `crewship holds resume queue`")
	go func() {
		t := time.NewTicker(queueHoldPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			e.mu.Lock()
			stopping := e.stopping
			e.mu.Unlock()
			if stopping {
				return
			}
			if queueHeld() {
				continue
			}
			n := e.ReattachInProgressMissions(ctx)
			if n == 0 && queueHeld() {
				// The hold came back before the scan ran; nothing was
				// re-attached, so keep waiting instead of dropping them.
				continue
			}
			if n > 0 {
				e.logger.Info("re-attached in-progress missions after the queue hold was resumed", "count", n)
			}
			return
		}
	}()
	return 0, true
}
