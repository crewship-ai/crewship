package api

import (
	"encoding/json"
	"net/http"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// withheldResultText stands where a result would be, so that every client says
// why it is missing instead of reporting that the agent wrote nothing.
const withheldResultText = "You do not have access to this result. Ask an administrator of the workspace."

// readableSetup leaves out what the setup of a crew printed, see setupfail. A task
// that corrects earlier work repeats the last comment in its description.
func (t *missionTaskResponse) readableSetup() {
	t.ErrorMessage = setupfail.Optional(t.ErrorMessage)
	if t.Description != nil {
		text := setupfail.WorkText(*t.Description)
		t.Description = &text
	}
}

// withholdTaskText replaces what the agents wrote about tasks whose conversation
// the caller may not read. The tasks and their status stay. What cannot be
// checked is withheld.
func (h *MissionHandler) withholdTaskText(r *http.Request, tasks []missionTaskResponse) {
	var ids []string
	for i := range tasks {
		ids = append(ids, tasks[i].ID)
	}
	if len(ids) == 0 {
		return
	}
	readable := map[string]bool{}
	if raw, err := json.Marshal(ids); err == nil {
		rows, err := h.db.QueryContext(r.Context(), `SELECT mt.id FROM mission_tasks mt JOIN missions m ON m.id=mt.mission_id
 WHERE mt.id IN (SELECT value FROM json_each(?)) AND `+chataudience.MissionTaskReadSQL,
			append([]any{string(raw)}, chataudience.MissionTaskReadArgs(runViewer(r))...)...)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id string
				if err = rows.Scan(&id); err != nil {
					break
				}
				readable[id] = true
			}
			if err == nil {
				err = rows.Err()
			}
		}
		if err != nil {
			h.logger.Error("task text audience", "error", err)
		}
	}
	for i := range tasks {
		t := &tasks[i]
		if readable[t.ID] {
			t.readableSetup()
			continue
		}
		if t.ResultSummary != nil && *t.ResultSummary != "" {
			text := withheldResultText
			t.ResultSummary = &text
		}
		t.readableSetup()
		t.ErrorMessage, t.HandoffContext, t.EvaluationNotes = nil, nil, nil
	}
}
