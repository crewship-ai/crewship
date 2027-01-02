package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
)

const approvalOwners = "agent_approval_owners"

// unanswered lists the agents that return with nobody who answers for their
// approvals: no recorded creator, and no person set. Nobody is guessed. Until
// somebody is set, a request that needs a second approver can only be rejected.
// An agent that is here today is not listed, because nothing changes for it.
func (r *todaysRights) unanswered(dump *DBDump) RestoreChange {
	change := RestoreChange{
		What: "Agents without a person responsible for approvals", State: RestoredRestricted,
		Next: "An Owner or Admin sets the person in the agent's settings. Then reject a request that waits and let the agent ask again.",
	}
	answered := map[string]bool{}
	for _, rows := range [][]map[string]any{r.rows[approvalOwners], dump.Tables[approvalOwners]} {
		for _, row := range rows {
			if rowString(row, "ended_at") == "" && rowString(row, "user_id") != "" {
				answered[rowString(row, "agent_id")] = true
			}
		}
	}
	for _, agent := range dump.Tables["agents"] {
		id := rowString(agent, "id")
		today, here := r.agents[id]
		if here && rowString(today, "deleted_at") == "" || answered[id] || rowString(agent, "created_by_user_id") != "" || rowString(agent, "deleted_at") != "" || r.trash.stays("agents", agent) {
			continue
		}
		change.Count++
		if name := ownName(agent); name != "" && len(change.Names) < maxChangeNames && !slices.Contains(change.Names, name) {
			change.Names = append(change.Names, name)
		}
	}
	slices.Sort(change.Names)
	return change
}

// keepCreators: who created an agent answers for it. An agent deleted here is
// written anew from the bundle, and keeps the creator known today, also when
// there is none: an older backup must not name somebody who was erased since.
func (r *todaysRights) keepCreators(dump *DBDump) {
	for _, row := range dump.Tables["agents"] {
		if today, here := r.agents[rowString(row, "id")]; here {
			if creator, has := today["created_by_user_id"]; has {
				row["created_by_user_id"] = creator
			}
		}
	}
}

// checkApprovalOwners stops the restore unless every agent that was here is
// here and has exactly today's creator and today's record of who answers.
func (r *todaysRights) checkApprovalOwners(ctx context.Context, tx *sql.Tx) error {
	want := map[string]map[string]map[string]any{}
	for _, row := range r.rows[approvalOwners] {
		agent := rowString(row, "agent_id")
		if want[agent] == nil {
			want[agent] = map[string]map[string]any{}
		}
		want[agent][rowString(row, "id")] = row
	}
	for _, id := range slices.Sorted(maps.Keys(r.agents)) {
		agents, err := readRowsTx(ctx, tx, "agents", `id=?`, id)
		if err != nil {
			return err
		}
		if len(agents) == 0 {
			if r.replace {
				continue // it was wiped, and the bundle does not have it
			}
			return fmt.Errorf("%w: agent %s", errApprovalOwnersChanged, id)
		}
		rows, err := readRowsTx(ctx, tx, approvalOwners, `agent_id=?`, id)
		if err != nil {
			return err
		}
		same := len(rows) == len(want[id]) && rowString(agents[0], "workspace_id") == r.workspace &&
			rowString(agents[0], "created_by_user_id") == rowString(r.agents[id], "created_by_user_id")
		for _, row := range rows {
			same = same && reflect.DeepEqual(row, want[id][rowString(row, "id")])
		}
		if !same {
			return fmt.Errorf("%w: agent %s", errApprovalOwnersChanged, id)
		}
	}
	return nil
}

var errApprovalOwnersChanged = errors.New("backup: who answers for the approvals of an agent would not stay as it is today. Nothing was restored")
