package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Store immutable batches since RemapIDs edits the dump's rows in place.
type credentialRelationBatch struct{ table, query, rows string }

func credentialRelationBatches(dump *DBDump) ([]credentialRelationBatch, error) {
	if dump == nil {
		return nil, nil
	}
	var batches []credentialRelationBatch
	for _, check := range credentialRelationChecks {
		query := "SELECT EXISTS(SELECT 1 FROM json_each(?) b JOIN credentials c ON c.id=b.value->>'credential_id' WHERE c.deleted_at IS NULL AND NOT EXISTS (SELECT 1 FROM " + check.table + " t WHERE t.credential_id=c.id AND " + check.match + "))"
		rows := dump.Tables[check.table]
		for len(rows) > 0 {
			n := min(256, len(rows))
			data, err := json.Marshal(rows[:n])
			if err != nil {
				return nil, fmt.Errorf("backup: encode %s for credential preflight: %w", check.table, err)
			}
			batches = append(batches, credentialRelationBatch{check.table, query, string(data)})
			rows = rows[n:]
		}
	}
	return batches, nil
}

func checkCredentialRelations(ctx context.Context, db privateArtifactTargetReader, batches []credentialRelationBatch) error {
	for _, batch := range batches {
		var conflict bool
		if err := db.QueryRowContext(ctx, batch.query, batch.rows).Scan(&conflict); err != nil {
			return fmt.Errorf("backup: check %s before restore: %w", batch.table, err)
		}
		if conflict {
			return fmt.Errorf("%w in %s; use a bundle matching the current access or recover into an isolated empty target and review access before use", ErrCredentialRelationshipConflict, batch.table)
		}
	}
	return nil
}
