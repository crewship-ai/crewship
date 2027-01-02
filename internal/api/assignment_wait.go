package api

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/work"
)

const (
	// maxAssignmentWait keeps one call below every limit on its way: Claude Code
	// gives up on a tool after 60 s, the sidecar's client and the write deadline
	// of the IPC listener after 30 s.
	maxAssignmentWait     = 20 * time.Second
	assignmentWaitRecheck = 500 * time.Millisecond
)

// assignmentStillRuns is what an agent reads when its wait ends before the work.
const assignmentStillRuns = "The work is still going on. Call get_assignment_result again now, or repeat the same request. " +
	"Do not end your answer before you have the result: nothing wakes you up when the work ends."

// assignmentLacksPlace is the answer about work that cannot start yet. The place
// it needs may be the one of the agent that asks, so that agent must not wait.
const assignmentLacksPlace = "The work has not started: there is no free place to run it, and your own run takes one. " +
	"If other work you handed over is still running, get its result first and then call get_assignment_result again. " +
	"Otherwise waiting does not help: end your answer, say that the work starts when a place is free, " +
	"and that you can be asked for the result afterwards."

// assignmentEnds are the statuses after which an assignment no longer changes.
var assignmentEnds = []string{"COMPLETED", "FAILED", "CANCELLED"}

// replyWithAssignment answers with the assignment. With ?wait_seconds it answers
// when the work ends, and at the latest after that time.
//
// Between two looks it holds neither a connection of the database nor a lock.
// Every look resolves the caller's rights again, so it ends as soon as the work
// may no longer be read or the run that asks is over. A stopped run also drops
// its connection, which ends the request.
func (h *AssignmentHandler) replyWithAssignment(w http.ResponseWriter, r *http.Request, assignmentID, wsID string) {
	var limit time.Duration
	if raw := r.URL.Query().Get("wait_seconds"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 0 {
			replyError(w, http.StatusBadRequest, "wait_seconds must be a whole number of seconds")
			return
		}
		limit = min(time.Duration(min(seconds, 3600))*time.Second, maxAssignmentWait)
	}
	a, asked, err := h.readAssignment(r, assignmentID, wsID)
	noPlace := false
	waits := func() bool {
		if err != nil || slices.Contains(assignmentEnds, a.Status) {
			return false
		}
		if limit > 0 {
			noPlace = h.lacksPlace(r, a)
		}
		return !noPlace
	}
	if limit > 0 && waits() {
		// The read deadline of the listener would end this request as if its
		// caller had gone.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(limit + 10*time.Second))
		over := time.NewTimer(limit)
		defer over.Stop()
		again := time.NewTicker(assignmentWaitRecheck)
		defer again.Stop()
	wait:
		for {
			select {
			case <-r.Context().Done():
				return
			case <-h.stopWaiting:
				break wait
			case <-over.C:
				break wait
			case <-again.C:
			}
			var reader workReader
			if a, reader, err = h.readAssignment(r, assignmentID, wsID); !waits() || reader != asked {
				break
			}
		}
		// The work may have ended, or been taken away, since the last look.
		if waits() {
			a, _, err = h.readAssignment(r, assignmentID, wsID)
		}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		replyError(w, http.StatusNotFound, "assignment not found")
	case err != nil:
		if r.Context().Err() == nil {
			replyInternalError(w, h.logger, "get assignment", err)
		}
	default:
		if limit > 0 && waits() {
			a.Next = assignmentStillRuns
		} else if noPlace {
			a.Next = assignmentLacksPlace
		}
		writeJSON(w, http.StatusOK, a)
	}
}

func (h *AssignmentHandler) lacksPlace(r *http.Request, a assignmentResult) bool {
	switch a.Status {
	case "QUEUED":
		// Work from before the work ledger says itself what it waits for.
		if a.QueuedReason != nil && *a.QueuedReason == "crew_budget" {
			return true
		}
	case "PENDING":
	default:
		return false
	}
	lacks, err := work.NewStore(h.db).AssignmentLacksPlace(r.Context(), a.ID)
	if err != nil && r.Context().Err() == nil {
		h.logger.Warn("wait for an assignment: is there a place for it", "assignment_id", a.ID, "error", err)
	}
	return lacks
}
