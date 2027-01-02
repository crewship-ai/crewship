package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// wentWithCrew matches a credential the system made for a service of a crew and
// deleted together with that crew.
const wentWithCrew = `workspace_id = ? AND deleted_at IS NOT NULL AND deleted_at != ''
				  AND provider = 'AUTO_MANAGED' AND created_by_actor_type = 'system'
				  AND provisioned_for_service IS NOT NULL
				  AND substr(provisioned_for_service, 1, ?) = ?
				  AND julianday(deleted_at) >= julianday(?)`

// credentialLinks say who a credential is given to, and what it holds. Deleting
// the credential removes them, so for one that is still deleted they do not
// return: a slot would be taken by a credential nobody can see.
var credentialLinks = []string{"credential_crews", "credential_bindings", "credential_fields", "agent_mcp_bindings", "agent_credentials"}

// deletedCredentials are those of the given ids that are deleted here, without
// the ones that return together with a crew.
func deletedCredentials(ctx context.Context, tx *sql.Tx, ids []string, returning []revivedCrew) (map[string]bool, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	deleted := map[string]bool{}
	read := func(gone bool, where string, args ...any) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM credentials WHERE id IN (SELECT value FROM json_each(?)) AND `+where, append([]any{string(list)}, args...)...)
		if err != nil {
			return fmt.Errorf("backup: find deleted credentials: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			deleted[id] = gone
		}
		return rows.Err()
	}
	if err := read(true, `deleted_at IS NOT NULL AND deleted_at != ''`); err != nil {
		return nil, err
	}
	for _, c := range returning {
		prefix := c.slug + "/"
		if err := read(false, wentWithCrew, c.workspaceID, len(prefix), prefix, c.deletedAt); err != nil {
			return nil, err
		}
	}
	return deleted, nil
}

// withoutDeletedCredentials takes the links of deleted credentials out of the
// rows of a table and counts them. A tool stays connected, without the
// credential. It runs when the credentials of the backup are in. A row that is
// here is left to the insert, which does not touch it.
func withoutDeletedCredentials(ctx context.Context, tx *sql.Tx, table string, rows []map[string]any, present primaryKeys) (kept []map[string]any, out int, err error) {
	if !slices.Contains(credentialLinks, table) {
		return rows, 0, nil
	}
	ids := map[string]bool{}
	for _, row := range rows {
		ids[rowString(row, "credential_id")] = true
	}
	deleted, err := deletedCredentials(ctx, tx, slices.Collect(maps.Keys(ids)), nil)
	if err != nil {
		return nil, 0, err
	}
	for _, row := range rows {
		if deleted[rowString(row, "credential_id")] {
			if table == "agent_mcp_bindings" {
				row = maps.Clone(row)
				row["credential_id"], row["credential_approved_by"] = nil, nil
			} else if here, err := present.here(ctx, tx, table, row); err != nil {
				return nil, 0, err
			} else if !here {
				out++
				continue
			}
		}
		kept = append(kept, row)
	}
	return kept, out, nil
}

// deletedCredentialLinks says, before anything is written, which links do not
// return because their credential is deleted here. What was deleted already when
// the backup was made is no loss and is not named.
func (r *todaysRights) deletedCredentialLinks(ctx context.Context, tx *sql.Tx, dump *DBDump) (change RestoreChange, err error) {
	names := map[string]string{}
	for _, row := range dump.Tables["credentials"] {
		if id := rowString(row, "id"); id != "" && rowString(row, "deleted_at") == "" {
			names[id] = withID(rowString(row, "name"), id)
		}
	}
	crews, err := revivedCrewsTx(ctx, tx, r.inTrash().returning("crews", dump.Tables["crews"]))
	if err != nil {
		return change, err
	}
	deleted, err := deletedCredentials(ctx, tx, slices.Collect(maps.Keys(names)), crews)
	if err != nil {
		return change, err
	}
	present, named := primaryKeys{}, map[string]bool{}
	for _, table := range credentialLinks {
		for _, row := range r.inTrash().returning(table, dump.Tables[table]) {
			id := rowString(row, "credential_id")
			if !deleted[id] {
				continue
			}
			here, err := present.here(ctx, tx, table, row)
			if err != nil {
				return change, err
			}
			if !here {
				change.Count++
				named[names[id]] = true
			}
		}
	}
	change.What, change.State = "Access to credentials that are deleted here", RestoredNot
	change.Next = "Nothing to do for the deleted credential. Give the new one to the crew or the agent."
	change.Names = slices.Sorted(maps.Keys(named))
	if len(change.Names) > maxChangeNames {
		change.Names = change.Names[:maxChangeNames]
	}
	return change, nil
}
