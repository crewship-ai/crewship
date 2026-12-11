package backup

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// memberRemovalFence keeps a member removed after a bundle was made out of
// that bundle's restore.
//
// Removing a member deletes the workspace_members row and the person's
// crew_members rows in that workspace; the API remembers the removal in
// workspace_member_removals (target-local, outside every workspace and crew
// bundle, and untouched by --replace). A restore of a bundle made before the
// removal skips the bundle's membership rows for that person, whatever the
// mode: a merge, a --replace and a fork (--as-workspace / --as-crew) alike.
// A fork reads the removals of the SOURCE workspace: the fork is a copy of
// it, and a person removed there must not reach the copy either.
//
// A removal made before the bundle is not consulted: the bundle has no row
// for the person unless they were added back, which clears the removal.
type memberRemovalFence struct {
	// workspaceID is the workspace whose removals apply: the bundle's own
	// workspace id as the bundle carried it, before any fork remap.
	workspaceID string
	// since is the bundle's creation time; only later removals count.
	since time.Time
}

// memberRemovalTables lists the tables a removal keeps out, each reported
// under its own name in RestoreStats.RevokedRowsKept. Rows of other tables
// that hang off a skipped workspace_members row (by foreign key) are skipped
// with it, as its deletion would have cascaded to them.
const (
	memberRemovalMembers = "workspace_members"
	memberRemovalCrew    = "crew_members"
)

// removedUsersTx returns the users removed from f.workspaceID after f.since.
func (f *memberRemovalFence) removedUsersTx(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	if f == nil || f.workspaceID == "" || f.since.IsZero() {
		return nil, nil
	}
	exists, err := tableExistsTx(ctx, tx, "workspace_member_removals")
	if err != nil || !exists {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT user_id, removed_at FROM workspace_member_removals WHERE workspace_id = ?`, f.workspaceID)
	if err != nil {
		return nil, fmt.Errorf("backup: read member removals: %w", err)
	}
	defer rows.Close()
	removed := map[string]bool{}
	for rows.Next() {
		var userID, removedAt string
		if err := rows.Scan(&userID, &removedAt); err != nil {
			return nil, fmt.Errorf("backup: scan member removal: %w", err)
		}
		at, err := time.Parse(time.RFC3339Nano, removedAt) // tsformat:allow: parses a stored value; the comparison is in Go, not SQL
		if err != nil {
			// An unreadable time fails closed: the removal stands.
			removed[userID] = true
			continue
		}
		if at.After(f.since) {
			removed[userID] = true
		}
	}
	return removed, rows.Err()
}

// applyMemberRemovalFenceTx drops from dump the membership rows of members
// removed after the bundle was made, and every row that references a dropped
// workspace_members row, and counts them in stats.RevokedRowsKept. It runs
// inside the restore transaction after PreInsert, so user ids have been
// reconciled to the target's and a --replace wipe has already run.
func applyMemberRemovalFenceTx(ctx context.Context, tx *sql.Tx, dump *DBDump, f *memberRemovalFence, stats *RestoreStats) error {
	if dump == nil || f == nil {
		return nil
	}
	removed, err := f.removedUsersTx(ctx, tx)
	if err != nil || len(removed) == 0 {
		return err
	}
	anchor := firstWorkspaceID(dump)
	inAnchor := func(workspaceID string) bool { return anchor == "" || workspaceID == anchor }

	kept := map[string]int{}
	// dropped[table] holds the referenced key values of the rows dropped
	// from table, so rows of other tables pointing at them follow.
	dropped := map[string]map[string]bool{}

	var members []map[string]any
	for _, row := range dump.Tables[memberRemovalMembers] {
		if removed[rowString(row, "user_id")] && inAnchor(rowString(row, "workspace_id")) {
			if dropped[memberRemovalMembers] == nil {
				dropped[memberRemovalMembers] = map[string]bool{}
			}
			if id := rowString(row, "id"); id != "" {
				dropped[memberRemovalMembers][id] = true
			}
			kept[memberRemovalMembers]++
			continue
		}
		members = append(members, row)
	}
	if kept[memberRemovalMembers] > 0 {
		dump.Tables[memberRemovalMembers] = members
	}

	if rows := dump.Tables[memberRemovalCrew]; len(rows) > 0 {
		crewWorkspace := map[string]string{}
		for _, c := range dump.Tables["crews"] {
			crewWorkspace[rowString(c, "id")] = rowString(c, "workspace_id")
		}
		var crewRows []map[string]any
		for _, row := range rows {
			if removed[rowString(row, "user_id")] {
				crewID := rowString(row, "crew_id")
				ws, known := crewWorkspace[crewID]
				if !known {
					err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM crews WHERE id = ?`, crewID).Scan(&ws)
					if err != nil && err != sql.ErrNoRows {
						return fmt.Errorf("backup: resolve crew of a removed member: %w", err)
					}
					// A crew the target does not know arrives with this
					// bundle, so it belongs to the bundle's workspace.
				}
				if ws == "" || inAnchor(ws) {
					kept[memberRemovalCrew]++
					continue
				}
			}
			crewRows = append(crewRows, row)
		}
		if kept[memberRemovalCrew] > 0 {
			dump.Tables[memberRemovalCrew] = crewRows
		}
	}

	if err := dropMemberRemovalDependentsTx(ctx, tx, dump, dropped, kept); err != nil {
		return err
	}
	for table, n := range kept {
		if n == 0 {
			continue
		}
		if stats.RevokedRowsKept == nil {
			stats.RevokedRowsKept = map[string]int{}
		}
		stats.RevokedRowsKept[table] += n
	}
	return nil
}

// dropMemberRemovalDependentsTx removes, until nothing changes, every bundle
// row whose foreign key points at a row already dropped. A skipped member row
// would otherwise leave its children (resource grants, preset selections)
// failing the restore's foreign key check, or granting through a membership
// that no longer exists.
func dropMemberRemovalDependentsTx(ctx context.Context, tx *sql.Tx, dump *DBDump, dropped map[string]map[string]bool, kept map[string]int) error {
	if len(dropped) == 0 {
		return nil
	}
	tables := make([]string, 0, len(dump.Tables))
	for table, rows := range dump.Tables {
		if len(rows) > 0 {
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	edges := map[string][]foreignKeyEdge{}
	for _, table := range tables {
		e, err := foreignKeysTx(ctx, tx, table)
		if err != nil {
			return err
		}
		edges[table] = e
	}
	for changed := true; changed; {
		changed = false
		for _, table := range tables {
			var hit []foreignKeyEdge
			for _, e := range edges[table] {
				if len(dropped[e.refTable]) > 0 && e.refColumn == "id" {
					hit = append(hit, e)
				}
			}
			if len(hit) == 0 {
				continue
			}
			var keep []map[string]any
			n := 0
			for _, row := range dump.Tables[table] {
				gone := false
				for _, e := range hit {
					if v := rowString(row, e.column); v != "" && dropped[e.refTable][v] {
						gone = true
						break
					}
				}
				if !gone {
					keep = append(keep, row)
					continue
				}
				n++
				if id := rowString(row, "id"); id != "" {
					if dropped[table] == nil {
						dropped[table] = map[string]bool{}
					}
					dropped[table][id] = true
				}
			}
			if n > 0 {
				dump.Tables[table] = keep
				kept[table] += n
				changed = true
			}
		}
	}
	return nil
}

// foreignKeysTx is introspectForeignKeys inside a transaction.
func foreignKeysTx(ctx context.Context, tx *sql.Tx, table string) ([]foreignKeyEdge, error) {
	if !sqlIdentifierRe.MatchString(table) {
		return nil, fmt.Errorf("backup: invalid table identifier %q", table)
	}
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_list(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("backup: foreign_key_list(%s): %w", table, err)
	}
	defer rows.Close()
	var out []foreignKeyEdge
	for rows.Next() {
		var (
			id, seq                  int
			refTable, from           string
			to                       sql.NullString
			onUpdate, onDelete, mtch string
		)
		if err := rows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &mtch); err != nil {
			return nil, err
		}
		if from == "" || refTable == "" {
			continue
		}
		col := to.String
		if col == "" {
			col = "id"
		}
		out = append(out, foreignKeyEdge{column: from, refTable: refTable, refColumn: col})
	}
	return out, rows.Err()
}
