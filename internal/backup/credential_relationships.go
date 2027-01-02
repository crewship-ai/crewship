package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// These relations are physically deleted. Historical removals have no ledger,
// so an existing live credential on the target is authoritative. Check the
// source identities before a fork remaps them, and repeat inside the writer
// transaction before a replace can remove the evidence. A clean target has no
// local credential and can restore the bundle normally.
var ErrCredentialRelationshipConflict = errors.New("backup: credential access differs from the target")

var credentialRelationChecks = []struct {
	table string
	match string
}{
	{"agent_credentials", `t.id = b.value->>'id' AND t.agent_id = b.value->>'agent_id'
		AND t.env_var_name IS b.value->>'env_var_name'
		AND t.priority IS coalesce(b.value->>'priority', 0)
		AND t.mount_type IS coalesce(b.value->>'mount_type', 'env')
		AND t.expires_at IS b.value->>'expires_at'
		AND t.lease_source IS b.value->>'lease_source'
		AND t.lease_issued_at IS b.value->>'lease_issued_at'
		AND t.lease_request_id IS b.value->>'lease_request_id'`},
	{"credential_fields", `t.key = b.value->>'key' AND t.value IS b.value->>'value'
		AND t.encrypted_value IS b.value->>'encrypted_value'
		AND t.is_secret IS coalesce(b.value->>'is_secret', 1)`},
	{"credential_crews", `t.crew_id = b.value->>'crew_id'`},
	{"credential_bindings", `t.id = b.value->>'id' AND t.workspace_id = b.value->>'workspace_id'
		AND t.scope IS b.value->>'scope' AND t.slot IS b.value->>'slot'
		AND t.crew_id IS b.value->>'crew_id' AND t.agent_id IS b.value->>'agent_id'
		AND t.bedrock_model IS b.value->>'bedrock_model'
		AND t.inherited_from_binding_id IS b.value->>'inherited_from_binding_id'
		AND t.bedrock_model_overridden IS coalesce(b.value->>'bedrock_model_overridden', 0)`},
}

// credentialFieldKept is the rule for a field when today's row stays whatever the
// backup holds. A sign-in that renews itself changes its fields all the time, so
// only a field that is gone or changed its kind counts.
const credentialFieldKept = `t.key = b.value->>'key' AND t.is_secret IS coalesce(b.value->>'is_secret', 1)`

// differentAccess selects the rows of a table in the backup that give access to
// a live credential otherwise than it is given today.
func differentAccess(columns, table, match string) string {
	return "SELECT " + columns + " FROM json_each(?) b JOIN credentials c ON c.id=b.value->>'credential_id' LEFT JOIN agents a ON a.id=b.value->>'agent_id' AND a.workspace_id=c.workspace_id" +
		" WHERE c.deleted_at IS NULL AND NOT EXISTS (SELECT 1 FROM " + table + " t WHERE t.credential_id=c.id AND " + match + ")"
}

const differentAccessNamed = 5

// Store immutable batches since RemapIDs edits the dump's rows in place.
type credentialRelationBatch struct{ table, query, rows, workspace string }

// credentialRelationBatches prepares the comparison. fieldsStay is only for a
// restore that never writes over a field that is here, and that remaps no id.
// The own access of an agent that stays in the trash is not compared: what is
// here of it stays, and the rest was taken out.
func credentialRelationBatches(dump *DBDump, trash *keptTrash, fieldsStay bool) ([]credentialRelationBatch, error) {
	if dump == nil {
		return nil, nil
	}
	var batches []credentialRelationBatch
	for _, check := range credentialRelationChecks {
		match := check.match
		if fieldsStay && check.table == "credential_fields" {
			match = credentialFieldKept
		}
		query := differentAccess("c.id, c.name, COALESCE(c.workspace_id,''), COALESCE(b.value->>'agent_id',''), COALESCE(a.name,''), COALESCE(b.value->>'key','')", check.table, match) +
			fmt.Sprintf(" LIMIT %d", differentAccessNamed+1)
		compared := dump.Tables[check.table]
		if check.table == "agent_credentials" || check.table == "credential_bindings" {
			compared = slices.DeleteFunc(slices.Clone(compared), func(row map[string]any) bool {
				own := check.table == "agent_credentials" || rowString(row, "scope") == "AGENT"
				return own && trash.stays("agents", map[string]any{"id": row["agent_id"]})
			})
		}
		parts, err := credentialRows(check.table, compared)
		if err != nil {
			return nil, err
		}
		for _, rows := range parts {
			batches = append(batches, credentialRelationBatch{check.table, query, rows, dump.WorkspaceID})
		}
	}
	return batches, nil
}

func credentialRows(table string, rows []map[string]any) (parts []string, err error) {
	for part := range slices.Chunk(rows, 256) {
		data, err := json.Marshal(part)
		if err != nil {
			return nil, fmt.Errorf("backup: encode %s for credential preflight: %w", table, err)
		}
		parts = append(parts, string(data))
	}
	return parts, nil
}

// agentsWithOtherAccess are the agents whose own access to a live credential is
// different today from the given rows of the backup.
func agentsWithOtherAccess(ctx context.Context, tx *sql.Tx, bundle map[string][]map[string]any) (map[string]bool, error) {
	other := map[string]bool{}
	for _, check := range credentialRelationChecks {
		if check.table != "agent_credentials" && check.table != "credential_bindings" {
			continue
		}
		parts, err := credentialRows(check.table, bundle[check.table])
		if err != nil {
			return nil, err
		}
		for _, part := range parts {
			rows, err := tx.QueryContext(ctx, differentAccess("DISTINCT b.value->>'agent_id'", check.table, check.match)+" AND b.value->>'agent_id' IS NOT NULL", part)
			if err != nil {
				return nil, fmt.Errorf("backup: check %s before restore: %w", check.table, err)
			}
			for rows.Next() {
				var agent string
				if err := rows.Scan(&agent); err != nil {
					_ = rows.Close()
					return nil, err
				}
				other[agent] = true
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return nil, err
			}
		}
	}
	return other, nil
}

type rowsReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func checkCredentialRelations(ctx context.Context, db rowsReader, batches []credentialRelationBatch) error {
	for _, batch := range batches {
		named, err := batch.differences(ctx, db)
		if err != nil {
			return fmt.Errorf("backup: check %s before restore: %w", batch.table, err)
		}
		if len(named) == 0 {
			continue
		}
		if len(named) > differentAccessNamed {
			named = append(named[:differentAccessNamed], "and more")
		}
		return fmt.Errorf("%w in %s: %s. Nothing was restored. %s", ErrCredentialRelationshipConflict, batch.table, strings.Join(named, "; "), elsewhere)
	}
	return nil
}

func (batch credentialRelationBatch) differences(ctx context.Context, db rowsReader) (named []string, err error) {
	rows, err := db.QueryContext(ctx, batch.query, batch.rows)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var credential, name, workspace, agent, agentName, field string
		if err := rows.Scan(&credential, &name, &workspace, &agent, &agentName, &field); err != nil {
			return nil, err
		}
		// Names of another workspace are not for whoever restores this one.
		if workspace == batch.workspace {
			credential, agent = withID(name, credential), withID(agentName, agent)
		}
		said := "credential " + credential
		if field != "" {
			said = "field " + field + " of " + said
		}
		if agent != "" {
			said = "agent " + agent + ", " + said
		}
		named = append(named, said)
	}
	return named, rows.Err()
}

func withID(name, id string) string {
	if name == "" {
		return id
	}
	return name + " (" + id + ")"
}
