package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// dumpRowOrder returns the ORDER BY clause that makes a table's dump follow
// insertion order. Without it SQLite returns rows in whatever order the chosen
// index yields: credential_bindings came back sorted by scope, so inherited
// AGENT bindings preceded the CREW rule they point at, and a restore of that
// dump tripped trg_bedrock_binding_metadata_insert. A WITHOUT ROWID table has
// no rowid; its primary key order is already deterministic.
func dumpRowOrder(ctx context.Context, tx *sql.Tx, table string) (string, error) {
	var ddl sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT sql FROM sqlite_master WHERE type='table' AND name = ?`, table,
	).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("backup: read definition of %s: %w", table, err)
	}
	if strings.Contains(strings.ToUpper(ddl.String), "WITHOUT ROWID") {
		return "", nil
	}
	return " ORDER BY rowid", nil
}

// selfParentColumns names, per table, a column that references another row
// of the same table. A restore inserts the referenced row first, because a
// BEFORE INSERT trigger may look the parent up immediately, which deferred
// foreign keys do not cover: trg_bedrock_binding_metadata_insert raises
// ABORT for an inherited binding whose CREW rule has not landed yet, and
// INSERT OR IGNORE does not swallow RAISE(ABORT).
var selfParentColumns = map[string]string{
	"credential_bindings": "inherited_from_binding_id",
}

// parentFirstRows orders rows so that a row whose parentColumn names the id
// of another row in rows comes after that row. Rows keep their relative order
// otherwise, so a bundle already in parent-first order is unchanged. Bundles
// written before the dump was ordered by rowid need this at restore time.
// A reference cycle (impossible under the schema's CHECKs) keeps its rows in
// bundle order after everything else.
func parentFirstRows(rows []map[string]any, parentColumn string) []map[string]any {
	index := make(map[string]int, len(rows))
	for i, row := range rows {
		if id, ok := row["id"].(string); ok && id != "" {
			if _, dup := index[id]; !dup {
				index[id] = i
			}
		}
	}
	const (
		unvisited = iota
		visiting
		done
	)
	state := make([]int, len(rows))
	ordered := make([]map[string]any, 0, len(rows))
	var cyclic []int
	var visit func(i int) bool
	visit = func(i int) bool {
		switch state[i] {
		case done:
			return true
		case visiting:
			return false
		}
		state[i] = visiting
		if parent, ok := rows[i][parentColumn].(string); ok && parent != "" {
			if p, ok := index[parent]; ok && p != i {
				if !visit(p) {
					state[i] = unvisited
					return false
				}
			}
		}
		state[i] = done
		ordered = append(ordered, rows[i])
		return true
	}
	for i := range rows {
		if state[i] == unvisited && !visit(i) {
			cyclic = append(cyclic, i)
		}
	}
	for _, i := range cyclic {
		if state[i] != done {
			state[i] = done
			ordered = append(ordered, rows[i])
		}
	}
	return ordered
}
