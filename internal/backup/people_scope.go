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

// peopleLast returns tables with users moved to the end.
func peopleLast(tables []string) []string {
	out := slices.DeleteFunc(slices.Clone(tables), func(t string) bool { return t == "users" })
	if len(out) < len(tables) {
		out = append(out, "users")
	}
	return out
}

// includeReferencedPeople widens the scope of users to everybody a row already
// in dump points at. The links are read from the schema, so a table added later
// is covered without a change here. Without them a restore into another
// database fails on the missing person, also for an optional author who left
// long ago. Nobody else on the instance is added.
func includeReferencedPeople(ctx context.Context, tx *sql.Tx, dump *DBDump, where string, args []any) (string, []any, error) {
	people := map[string]bool{}
	for table, rows := range dump.Tables {
		if len(rows) == 0 {
			continue
		}
		columns, err := columnsLinkedToPeople(ctx, tx, table)
		if err != nil {
			return "", nil, err
		}
		for _, row := range rows {
			for _, column := range columns {
				if id := rowString(row, column); id != "" {
					people[id] = true
				}
			}
		}
	}
	ids := make([]string, 0, len(people))
	for id := range people {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	raw, err := json.Marshal(ids)
	if err != nil {
		return "", nil, err
	}
	return "(" + where + ") OR id IN (SELECT value FROM json_each(?))", append(slices.Clone(args), string(raw)), nil
}

// columnsLinkedToPeople are the columns of table with a foreign key to users.
func columnsLinkedToPeople(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT "from" FROM pragma_foreign_key_list(?) WHERE "table"='users' COLLATE NOCASE`, table)
	if err != nil {
		return nil, fmt.Errorf("backup: links of %s to people: %w", table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return nil, err
		}
		out = append(out, column)
	}
	return out, rows.Err()
}

// ErrMissingPeople means that a bundle names people it does not carry.
var ErrMissingPeople = errors.New("backup: the bundle names people it does not carry")

// authorsThatMayBeUnknown are cleared instead (clearMissingPageAuthors).
var authorsThatMayBeUnknown = map[string]bool{"page_versions.author_user_id": true, "page_rule_authors.set_by_user_id": true}

// refuseMissingPeople stops a restore before its first write when a row points
// at a person who is neither in the bundle nor on this server. Releases up to
// 1.0.0-rc.5 left out people who only made something and are in no crew.
// Nobody else is put in their place: the work would look like that person's.
func refuseMissingPeople(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	if exists, err := tableExistsTx(ctx, tx, "users"); err != nil || !exists {
		return err
	}
	known := map[string]bool{}
	for _, row := range dump.Tables["users"] {
		known[rowString(row, "id")] = true
	}
	missing := map[string][]string{} // person, where
	for _, table := range BackupTables {
		rows := dump.Tables[table]
		if len(rows) == 0 || table == "users" {
			continue
		}
		columns, err := columnsLinkedToPeople(ctx, tx, table)
		if err != nil {
			return err
		}
		for _, column := range columns {
			place := table + "." + column
			if authorsThatMayBeUnknown[place] {
				continue
			}
			for _, row := range rows {
				id := rowString(row, column)
				if id == "" || known[id] || slices.Contains(missing[id], place) {
					continue
				}
				if missing[id] == nil {
					var here bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=?)`, id).Scan(&here); err != nil {
						return fmt.Errorf("backup: look for a person: %w", err)
					}
					if here {
						known[id] = true
						continue
					}
				}
				missing[id] = append(missing[id], place)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var lines []string
	for id, places := range missing {
		lines = append(lines, id+" ("+strings.Join(places, ", ")+")")
	}
	slices.Sort(lines)
	const most = 5
	rest := ""
	if len(lines) > most {
		rest = fmt.Sprintf(" and %d more", len(lines)-most)
		lines = lines[:most]
	}
	return fmt.Errorf("%w: %s%s. Nothing was restored. Make the backup again with this release on the server it comes from, or restore it on a server that has these people", ErrMissingPeople, strings.Join(lines, "; "), rest)
}
