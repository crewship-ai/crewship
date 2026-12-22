package backup

import (
	"context"
	"database/sql"
)

// clearMissingPageAuthors makes an author who is in neither the bundle nor the
// target unknown, as deleting that user would (both columns are ON DELETE SET
// NULL). A bundle written before the users scope covered these columns names
// people it does not carry once they have left the workspace. A page rule with an
// unknown author waits for somebody to approve it.
func clearMissingPageAuthors(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	for _, ref := range []struct{ table, column string }{
		{"page_versions", "author_user_id"}, {"page_rule_authors", "set_by_user_id"},
	} {
		if exists, err := tableHasColumn(ctx, tx, ref.table, ref.column); err != nil {
			return err
		} else if !exists {
			continue
		}
		cleared := map[any]bool{}
		for _, row := range dump.Tables[ref.table] {
			user := row[ref.column]
			if user == nil || cleared[user] {
				continue
			}
			cleared[user] = true
			if _, err := tx.ExecContext(ctx, `UPDATE `+ref.table+` SET `+ref.column+` = NULL
				WHERE `+ref.column+` = ? AND NOT EXISTS (SELECT 1 FROM users WHERE id = ?)`, user, user); err != nil {
				return err
			}
		}
	}
	return nil
}
