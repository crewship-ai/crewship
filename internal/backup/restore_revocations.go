package backup

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// revocationTombstoneTables are the tables whose deleted row is a revocation:
// a leaked webhook token, a deleted credential, a withdrawn invitation or
// public link, a closed port exposure, a withdrawn trust grant. A restore
// re-asserts the bundle's truth for user data and purges a colliding target
// tombstone (purgeTombstonesTx), but for these tables that would bring the
// revoked capability back live. Their target tombstones are kept and the
// colliding bundle rows are ignored and counted in RestoreStats.RevokedRowsKept.
//
// A table here without an id or deleted_at column is never purged anyway; it
// is listed so a later soft-delete column cannot silently opt it into revival.
var revocationTombstoneTables = map[string]bool{
	"pipeline_webhooks":      true,
	"credentials":            true,
	"credential_fields":      true,
	"agent_credentials":      true,
	"workspace_invitations":  true,
	"page_public_tokens":     true,
	"page_webhooks":          true,
	"port_exposures":         true,
	"waitpoint_trust_grants": true,
}

// countTargetTombstonesTx counts target rows of table that are soft-deleted
// and share an id with a bundle row. Those bundle rows will not land: INSERT
// OR IGNORE meets the kept tombstone. Chunked like purgeTombstonesTx.
func countTargetTombstonesTx(ctx context.Context, tx *sql.Tx, table string, rows []map[string]any) (int, error) {
	const chunkSize = 500
	ids := make([]any, 0, len(rows))
	for _, row := range rows {
		if v, ok := row["id"]; ok && v != nil {
			ids = append(ids, v)
		}
	}
	total := 0
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		batch := ids[start:end]
		query := fmt.Sprintf(
			"SELECT COUNT(*) FROM %s WHERE deleted_at IS NOT NULL AND deleted_at != '' AND id IN (%s)",
			quoteIdent(table),
			strings.TrimSuffix(strings.Repeat("?,", len(batch)), ","),
		)
		var n int
		if err := tx.QueryRowContext(ctx, query, batch...).Scan(&n); err != nil {
			return 0, fmt.Errorf("backup: count revoked rows in %s: %w", table, err)
		}
		total += n
	}
	return total, nil
}
