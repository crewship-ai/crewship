package api

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// runWithheldText tells a person that a run is not for them. It does not say what
// the run has to do with.
const runWithheldText = "You do not have access to the content of this run. Ask an administrator of the workspace."

// runViewer is the person asking, or "" when there is none.
func runViewer(r *http.Request) string {
	if user := UserFromContext(r.Context()); user != nil {
		return user.ID
	}
	return ""
}

// requireRunRead answers a run outside the caller's audience with the reason and
// reports whether the handler may go on. It records nothing: call recordRunReads
// once the answer is complete, or a read that failed would count as one that
// happened.
func (h *PipelineHandler) requireRunRead(w http.ResponseWriter, r *http.Request, workspaceID, runID string) bool {
	allowed, err := chataudience.CanReadRoutineRun(r.Context(), h.db, workspaceID, runID, runViewer(r))
	if err != nil {
		h.logger.Error("run audience", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "load run")
		return false
	}
	if !allowed {
		replyError(w, http.StatusForbidden, runWithheldText)
	}
	return allowed
}

// runReadOnlyText is why a person who may read a run may not repeat it, signal it
// or change what is noted on it.
const runReadOnlyText = "You can read this run, but not repeat or change it. It repeats a conversation, or where its inputs came from was not recorded. The people in the conversation, owners and admins can. You can start the routine yourself."

// mayChangeRun answers with a status and its reason when the caller may not act
// on a run. A manager reads a run from somebody else's chat and leaves it as it is.
// An answer that says what the run says is recorded by the handler.
func (h *PipelineHandler) mayChangeRun(r *http.Request, workspaceID, runID string) (int, string, error) {
	allowed, err := chataudience.CanReadRoutineRun(r.Context(), h.db, workspaceID, runID, runViewer(r))
	if err != nil {
		return 0, "", err
	}
	if !allowed {
		return http.StatusForbidden, runWithheldText, nil
	}
	if allowed, err = chataudience.CanChangeRoutineRun(r.Context(), h.db, workspaceID, runID, runViewer(r)); err != nil {
		return 0, "", err
	}
	if !allowed {
		return http.StatusForbidden, runReadOnlyText, nil
	}
	return 0, "", nil
}

// recordRunReads records those runs of a complete answer that only the caller's
// role opens. Call it right before the answer is written, and only for reads: a
// change records before it takes effect or together with it. It answers the request
// and returns false when that failed, since nothing may leave without its record.
func (h *PipelineHandler) recordRunReads(w http.ResponseWriter, r *http.Request, workspaceID string, runIDs []string) bool {
	err := chataudience.RecordRunReads(r.Context(), h.db, workspaceID, runViewer(r), runIDs)
	if err != nil {
		h.logger.Error("record reading runs", "error", err)
		replyError(w, http.StatusInternalServerError, "list runs")
	}
	return err == nil
}

// recordPendingRunReads is recordRunReads for the inputs of queued starts.
func (h *PipelineHandler) recordPendingRunReads(w http.ResponseWriter, r *http.Request, workspaceID string, pendingIDs []string) bool {
	err := chataudience.RecordPendingRunReads(r.Context(), h.db, workspaceID, runViewer(r), pendingIDs)
	if err != nil {
		h.logger.Error("record reading queued runs", "error", err)
		replyError(w, http.StatusInternalServerError, "read pending inputs")
	}
	return err == nil
}

// requireRunChange is requireRunRead for what changes the run.
func (h *PipelineHandler) requireRunChange(w http.ResponseWriter, r *http.Request, workspaceID, runID string) bool {
	code, why, err := h.mayChangeRun(r, workspaceID, runID)
	if err != nil {
		h.logger.Error("run audience", "error", err, "run_id", runID)
		code, why = http.StatusInternalServerError, "load run"
	}
	if code != 0 {
		replyError(w, code, why)
	}
	return code == 0
}

// pendingInputsWithheld names those of the queued starts whose inputs the viewer
// may not read.
func (h *PipelineHandler) pendingInputsWithheld(ctx context.Context, workspaceID, userID string, ids []string) (map[string]bool, error) {
	asked, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := h.db.QueryContext(ctx, `SELECT q.id FROM pending_runs q WHERE q.workspace_id=? AND q.id IN (SELECT value FROM json_each(?)) AND NOT `+chataudience.PendingRunReadSQL("q"),
		append([]any{workspaceID, string(asked)}, chataudience.PendingRunReadArgs(userID)...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *pendingRunReceipt) withholdInputs() {
	r.Inputs, r.LastError, r.InputsWithheld = map[string]any{}, "", true
}

// runsWithheld reports whether a list of runs leaves some out because the viewer
// may not read them, so that a short or empty list can say so. where and args
// select the same newest runs as the list, from pipeline_runs r.
func (h *PipelineHandler) runsWithheld(r *http.Request, where string, args []any, limit int) bool {
	if role := RoleFromContext(r.Context()); role == "OWNER" || role == "ADMIN" || role == "MANAGER" {
		return false
	}
	var withheld bool
	args = append(append(append([]any{}, args...), limit), chataudience.RoutineRunReadArgs(runViewer(r))...)
	if err := h.db.QueryRowContext(r.Context(), `SELECT EXISTS (SELECT 1 FROM (SELECT r.id,r.workspace_id FROM pipeline_runs r WHERE `+where+` ORDER BY r.created_at DESC LIMIT ?) newest WHERE NOT `+chataudience.RoutineRunReadSQL("newest.id", "newest.workspace_id")+`)`, args...).Scan(&withheld); err != nil {
		h.logger.Warn("runs left out of a list", "error", err)
	}
	return withheld
}
