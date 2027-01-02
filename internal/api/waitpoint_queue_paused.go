package api

import (
	"context"

	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

// queuePausedHeader tells the chat card's client what the waitpoint route says
// in its body. The card's own schema refuses unknown fields, so a page opened
// before an upgrade would read a saved answer as an unknown outcome.
const queuePausedHeader = "X-Crewship-Queue-Paused"

// waitpointDecided is the answer to a saved decision.
type waitpointDecided struct {
	OK       bool `json:"ok"`
	Approved bool `json:"approved"`
	// Only ever true, and only for an approved run that waits. Who approves
	// learns what happens to that run, not how the instance is set.
	QueuePaused bool `json:"queue_paused,omitempty"`
}

func queueHeld() bool { return quiesce.DefaultHolds().Held(quiesce.HoldQueue) }

// runWaitsForQueue says whether an approved run stays parked because the
// instance queue hold is set. Call it after the decision is saved.
//
// A nested or test run is not parked and goes on during the hold, so only a run
// recorded as waiting counts. The hold is read again at the end, because an
// administrator can resume the queue in between. A backup's quiet window does
// not count: it ends by itself, no administrator resumes it.
func (h *PipelineHandler) runWaitsForQueue(ctx context.Context, runID string) bool {
	if runID == "" || h.runStore == nil || !queueHeld() {
		return false
	}
	rec, err := h.runStore.Get(ctx, runID)
	return err == nil && rec != nil && rec.Status == pipeline.RunStatusWaiting && queueHeld()
}

// answerWaitsForQueue says the same about the work that an answer in the Inbox
// started.
func (h *InboxHandler) answerWaitsForQueue(ctx context.Context, assignmentID string) bool {
	if assignmentID == "" || !queueHeld() {
		return false
	}
	var status string
	err := h.db.QueryRowContext(ctx, `SELECT status FROM assignments WHERE id=?`, assignmentID).Scan(&status)
	return err == nil && status == "PENDING" && queueHeld()
}
