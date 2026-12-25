package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

const artifactAddressesTable = "artifact_addresses"

// keepOutArtifactAddresses removes from the dump the short addresses that must
// not come with it, and names them. An address belongs to one workspace of the
// installation: a copy under a new name takes none of them, and a restore into
// the same workspace leaves out those another workspace has taken since.
func keepOutArtifactAddresses(ctx context.Context, db *sql.DB, dump *DBDump, copied bool) ([]string, error) {
	if dump == nil || len(dump.Tables[artifactAddressesTable]) == 0 {
		return nil, nil
	}
	var names []string
	kept := []map[string]any{}
	for _, row := range dump.Tables[artifactAddressesTable] {
		name, out := rowString(row, "name"), copied
		if !out {
			var workspace string
			err := db.QueryRowContext(ctx, `SELECT workspace_id FROM artifact_addresses WHERE name=?`, name).Scan(&workspace)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("backup: read artifact addresses: %w", err)
			}
			out = err == nil && workspace != rowString(row, "workspace_id")
		}
		if out {
			names = append(names, name)
		} else {
			kept = append(kept, row)
		}
	}
	dump.Tables[artifactAddressesTable] = kept
	slices.Sort(names)
	return names, nil
}

// makeRoomForArtifactAddress prepares the target for one address of the bundle.
// The name an artifact left behind when it was deleted here goes back to it with
// the restored artifact. An artifact that has another address here keeps that
// one, so the restored address has to land as an earlier one.
func makeRoomForArtifactAddress(ctx context.Context, tx *sql.Tx, row map[string]any) (earlier bool, err error) {
	name, workspace, page := rowString(row, "name"), rowString(row, "workspace_id"), rowString(row, "page_id")
	if page == "" {
		return false, nil
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM artifact_addresses WHERE name=? AND workspace_id=? AND page_id IS NULL`, name, workspace); err != nil {
		return false, fmt.Errorf("backup: return artifact address: %w", err)
	}
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_addresses WHERE page_id=? AND is_current=1 AND name<>?)`, page, name).Scan(&earlier); err != nil {
		return false, fmt.Errorf("backup: read artifact address: %w", err)
	}
	return earlier, nil
}
