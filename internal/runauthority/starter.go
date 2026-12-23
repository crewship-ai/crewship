package runauthority

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// StarterKey is where the host records, in the metadata of a routine step's
// run start, the person who started the routine. A schedule and a webhook have
// no such person, and work handed on from a chat is followed by its origin.
const StarterKey = "started_by_user_id"

// Starter is the person who started the routine a run belongs to, and that
// routine's own run, shared by all its steps. StartedAt is when the asked run
// itself started, if known.
type Starter struct{ UserID, RoutineRunID, StartedAt string }

// RoutineStarter reads the starter from the payload of a run.started entry.
// Only a start the host itself admitted counts; anything else has none.
func RoutineStarter(payload []byte) Starter {
	var start struct {
		TriggerType  string `json:"trigger_type"`
		HostAdmitted bool   `json:"host_admitted"`
		Metadata     struct {
			UserID       string `json:"started_by_user_id"`
			RoutineRunID string `json:"pipeline_run_id"`
		} `json:"metadata"`
	}
	if json.Unmarshal(payload, &start) != nil || !start.HostAdmitted || start.TriggerType != "ROUTINE" || start.Metadata.UserID == "" {
		return Starter{}
	}
	return Starter{UserID: start.Metadata.UserID, RoutineRunID: start.Metadata.RoutineRunID}
}

// ReadRoutineStarter is RoutineStarter of the one recorded start of this run.
// A run with no start, or with several, has none.
func ReadRoutineStarter(ctx context.Context, q Queryer, runID, agentID, workspaceID string) (Starter, error) {
	var starts int
	var payload, started string
	err := q.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(payload),''),COALESCE(MAX(ts),'') FROM journal_entries WHERE trace_id=? AND workspace_id=? AND agent_id=? AND entry_type='run.started'`, runID, workspaceID, agentID).Scan(&starts, &payload, &started)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Starter{}, fmt.Errorf("read who started run: %w", err)
	}
	if starts != 1 {
		return Starter{}, nil
	}
	starter := RoutineStarter([]byte(payload))
	if starter.UserID == "" {
		return Starter{}, nil
	}
	if starter.RoutineRunID == "" { // one step tried out on its own
		starter.RoutineRunID = runID
	}
	starter.StartedAt = started
	return starter, nil
}
