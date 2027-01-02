package backup

import (
	"context"
	"database/sql"
	"slices"
)

// KeepTodaysTrash gives tests the first look, the second one in the writing
// transaction, and the check before files are touched.
func KeepTodaysTrash(ctx context.Context, db *sql.DB, dump *DBDump) (stillSo, unharmed func(*sql.Tx) error, stay int, err error) {
	k, err := keepTodaysTrash(ctx, db, &ExtractedPayload{DBDump: dump})
	if err != nil {
		return nil, nil, 0, err
	}
	return func(tx *sql.Tx) error { return k.stillSo(ctx, tx, dump) }, func(tx *sql.Tx) error { return k.unharmed(ctx, tx) }, k.count(), nil
}

var ErrTrashLoss = errTrashLoss

// TrashTriggers lists what goes with a row by a trigger, for every table that
// goes with something in the trash, and the tables where that is not clear.
func TrashTriggers(ctx context.Context, db *sql.DB) (clear, opaque []string, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	s, err := readTrashSchema(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	seen, queue := map[string]bool{}, slices.Clone(s.replaces)
	for len(queue) > 0 {
		table := queue[0]
		queue = queue[1:]
		if seen[table] {
			continue
		}
		seen[table] = true
		if s.opaque[table] {
			opaque = append(opaque, table)
		}
		for _, link := range s.links[table] {
			if link.action != "CASCADE" {
				continue
			}
			queue = append(queue, link.table)
			var key int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_list(?) WHERE "from"=? AND lower("table")=lower(?) AND on_delete='CASCADE'`, link.table, link.from[0], table).Scan(&key); err != nil {
				return nil, nil, err
			}
			if key == 0 {
				clear = append(clear, table+" > "+link.table+"."+link.from[0])
			}
		}
	}
	slices.Sort(clear)
	slices.Sort(opaque)
	return clear, opaque, nil
}

func FilesOfTrashedAgents(ctx context.Context, db *sql.DB, dump *DBDump) ([]RestoreChange, func(crew, section, name string, dir bool) bool, error) {
	k, err := filesOfTrashedAgents(ctx, db, dump)
	return k.listed(), k.skipsFile, err
}
