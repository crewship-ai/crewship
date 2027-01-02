package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrRestorePostponed refuses a way to restore that this version does not offer.
var ErrRestorePostponed = errors.New("backup: this version restores a backup only into the workspace it was made of")

const wholeInstanceInstead = " Such a restore adds what is missing there and keeps everything that changed since. " +
	"To go back to a backup, to bring back a deleted workspace or to move to another server, restore a backup of the whole instance with `crewship recover`. Nothing was changed."

// PostponedRestore refuses a restore that would replace a workspace or land
// under a new name. The code for both stays for a later version.
func PostponedRestore(replace bool, asWorkspace, asCrew string) error {
	switch {
	case replace:
		return refuse(ErrRestorePostponed, "A workspace cannot be replaced by a backup."+wholeInstanceInstead)
	case asWorkspace != "" || asCrew != "":
		return refuse(ErrRestorePostponed, "A backup cannot become a new workspace."+wholeInstanceInstead)
	}
	return nil
}

// refusePostponed applies this to a workspace or crew backup, and refuses one
// whose workspace is not here any more. The same name proves nothing: another
// workspace may have taken it.
func refusePostponed(ctx context.Context, m *Manifest, t RestoreTargetSpec) error {
	if t.postponed {
		return nil
	}
	if err := PostponedRestore(t.Target == TargetReplace, map[bool]string{true: "new"}[t.Target == TargetNewWorkspace || t.Target == TargetCrew], ""); err != nil {
		return err
	}
	if t.WorkspaceByID == nil {
		return nil
	}
	state := SlugFree
	if ws := m.Contents.Workspace; ws != nil && ws.ID != "" {
		var err error
		if _, state, err = t.WorkspaceByID(ctx, ws.ID); err != nil {
			return err
		}
	}
	switch state {
	case SlugLive:
		return nil
	case SlugDeleted:
		return refuse(ErrRestorePostponed, "The workspace of this backup was deleted on this server."+wholeInstanceInstead)
	}
	return refuse(ErrRestorePostponed, "The workspace of this backup is not on this server."+wholeInstanceInstead)
}

// primaryKeys remembers the key columns of each table.
type primaryKeys map[string][]string

// here says whether a row with the same primary key is in the database.
func (k primaryKeys) here(ctx context.Context, tx *sql.Tx, table string, row map[string]any) (bool, error) {
	columns, known := k[table]
	if !known {
		rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) WHERE pk>0 ORDER BY pk`, table)
		if err != nil {
			return false, fmt.Errorf("backup: key of %s: %w", table, err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return false, fmt.Errorf("backup: key of %s: %w", table, err)
			}
			columns = append(columns, name)
		}
		if err := rows.Err(); err != nil {
			return false, fmt.Errorf("backup: key of %s: %w", table, err)
		}
		k[table] = columns
	}
	if len(columns) == 0 {
		return false, nil
	}
	query, args := "SELECT EXISTS(SELECT 1 FROM "+quoteIdent(table)+" WHERE ", make([]any, 0, len(columns))
	for i, name := range columns {
		value, ok := row[name]
		if !ok || value == nil {
			return false, nil
		}
		if i > 0 {
			query += " AND "
		}
		query += quoteIdent(name) + "=?"
		args = append(args, value)
	}
	var here bool
	if err := tx.QueryRowContext(ctx, query+")", args...).Scan(&here); err != nil {
		return false, fmt.Errorf("backup: look for a row of %s: %w", table, err)
	}
	return here, nil
}
