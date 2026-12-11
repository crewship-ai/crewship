package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/credhostgate"
)

// revocationTombstoneTables are the tables whose deleted row is a revocation:
// a leaked webhook token, a deleted credential, a withdrawn invitation or
// public link, a closed port exposure, a withdrawn trust grant, a deleted
// outbound notification channel (its endpoint and secret). A restore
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
	"notification_channels":  true,
}

// ErrRevokedTargetReplacement means wiping the target would erase the local
// evidence that an older bundle's capability is no longer authorized.
var ErrRevokedTargetReplacement = errors.New("backup: --replace would erase target revocation records")

// Check the same scoped rows the wipe can delete, including records absent
// from this particular bundle. Losing those would make a later restore unsafe.
func rejectRevokedTargetReplacement(ctx context.Context, tx *sql.Tx, scoped []ScopedTable, ids []string, incomingHosts map[string]string) error {
	for _, table := range scoped {
		if !revocationTombstoneTables[table.Name] {
			continue
		}
		columns, err := tableColumns(ctx, tx, table.Name)
		if err != nil {
			return err
		}
		var revoked []string
		if columns["deleted_at"] {
			revoked = append(revoked, "deleted_at IS NOT NULL AND deleted_at != ''")
		}
		if columns["revoked_at"] {
			revoked = append(revoked, "revoked_at IS NOT NULL")
		}
		switch table.Name {
		case "credentials":
			if columns["status"] {
				revoked = append(revoked, "status = 'REVOKED'")
			}
			if columns["allowed_hosts"] {
				filter, args := table.WorkspaceScopeFilterIDs(ids)
				if err := checkReplacementCredentialHosts(ctx, tx, filter, args, incomingHosts); err != nil {
					return err
				}
			}
		case "workspace_invitations":
			revoked = append(revoked, "token GLOB 'revoked:*' OR accepted_at IS NOT NULL")
		case "port_exposures":
			revoked = append(revoked, "status IN ('REVOKED','EXPIRED')")
		}
		if len(revoked) == 0 {
			continue
		}
		filter, args := table.WorkspaceScopeFilterIDs(ids)
		query := "SELECT EXISTS(SELECT 1 FROM " + quoteIdent(table.Name) + " WHERE (" + strings.Join(revoked, " OR ") + ") AND " + filter + ")"
		var found bool
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&found); err != nil {
			return fmt.Errorf("backup: inspect replacement target %s: %w", table.Name, err)
		}
		if found {
			return fmt.Errorf("%w in %s; use a plain restore to retain the target's records", ErrRevokedTargetReplacement, table.Name)
		}
	}
	return nil
}

// A replacement must retain the approved destinations of a host-bound
// credential, including one absent from the incoming dump. An unreadable
// target policy withholds delivery and must also survive replacement.
func checkReplacementCredentialHosts(ctx context.Context, tx *sql.Tx, scope string, args []any, incoming map[string]string) error {
	rows, err := tx.QueryContext(ctx, "SELECT id, allowed_hosts FROM credentials WHERE allowed_hosts IS NOT NULL AND ("+scope+")", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		target, bound, readable := credhostgate.Bound(raw)
		if !bound {
			continue
		}
		source, sourceBound, sourceReadable := credhostgate.Bound(incoming[id])
		if !readable || !sourceBound || !sourceReadable || !slices.Equal(source, target) {
			return fmt.Errorf("%w in credentials: approved hosts differ or cannot be verified; use a plain restore to retain the target policy", ErrRevokedTargetReplacement)
		}
	}
	return rows.Err()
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

// revivedCrew is a target crew tombstone that this restore brings back: the
// bundle holds the crew live under the same id.
type revivedCrew struct {
	workspaceID, slug, deletedAt string
}

// revivedCrewsTx lists the target crews soft-deleted under an id the bundle
// holds live. Read before purgeTombstonesTx removes those tombstones.
func revivedCrewsTx(ctx context.Context, tx *sql.Tx, rows []map[string]any) ([]revivedCrew, error) {
	var revived []revivedCrew
	for _, row := range rows {
		id, ok := row["id"].(string)
		if !ok || id == "" || rowString(row, "deleted_at") != "" {
			continue
		}
		var c revivedCrew
		err := tx.QueryRowContext(ctx,
			`SELECT workspace_id, COALESCE(slug,''), deleted_at FROM crews WHERE id = ? AND deleted_at IS NOT NULL AND deleted_at != ''`, id,
		).Scan(&c.workspaceID, &c.slug, &c.deletedAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("backup: read revived crew: %w", err)
		}
		if c.slug != "" {
			revived = append(revived, c)
		}
	}
	return revived, nil
}

// reviveCrewServiceCredentialsTx purges the tombstones of the auto-managed
// sidecar credentials that deleting a revived crew retired
// (removeCrewAutoCredentials, #2771). That retirement is a side effect of the
// crew deletion, not a revocation of a leaked secret: restoring the crew
// without them leaves its restored services without their passwords. Only a
// system-minted AUTO_MANAGED row tagged for that crew and deleted at or after
// the crew's own deletion qualifies; a credential someone deleted earlier, or
// any other credential, keeps its tombstone. Only ids the bundle holds live
// are touched.
func reviveCrewServiceCredentialsTx(ctx context.Context, tx *sql.Tx, rows []map[string]any, crews []revivedCrew) error {
	if len(crews) == 0 {
		return nil
	}
	for _, row := range rows {
		id, ok := row["id"].(string)
		if !ok || id == "" || rowString(row, "deleted_at") != "" {
			continue
		}
		for _, c := range crews {
			prefix := c.slug + "/"
			if _, err := tx.ExecContext(ctx, `DELETE FROM credentials
				WHERE id = ? AND workspace_id = ? AND deleted_at IS NOT NULL AND deleted_at != ''
				  AND provider = 'AUTO_MANAGED' AND created_by_actor_type = 'system'
				  AND provisioned_for_service IS NOT NULL
				  AND substr(provisioned_for_service, 1, ?) = ?
				  AND julianday(deleted_at) >= julianday(?)`,
				id, c.workspaceID, len(prefix), prefix, c.deletedAt,
			); err != nil {
				return fmt.Errorf("backup: revive crew service credential: %w", err)
			}
		}
	}
	return nil
}
