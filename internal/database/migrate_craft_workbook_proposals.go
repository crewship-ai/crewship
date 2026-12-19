package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
)

// Widen only the GridCraft ZIP case. The store verifies the actual workbook
// format and archive limits. Freeze the byte count in this migration so a
// future configuration change cannot change the schema on fresh installs.
// As in migrationCraftFileApps, rewriting the CHECK in place keeps proposal
// history, decision triggers and aggregate storage charges untouched.
func migrationCraftWorkbookProposals(ctx context.Context, tx *sql.Tx, _ *slog.Logger) error {
	const old = "CHECK(length(content) BETWEEN 1 AND 33554432)"
	const widened = "CHECK(length(content) BETWEEN 1 AND 33554432 OR (application_id='gridcraft' AND typeof(content)='blob' AND length(content) BETWEEN 33554433 AND 268435456 AND substr(content,1,2)=X'504B'))"
	ddl, err := tableCreateSQL(ctx, tx, "craft_native_proposals")
	if err != nil {
		return err
	}
	if strings.Contains(ddl, widened) {
		return nil
	}
	if strings.Count(ddl, old) != 1 {
		return fmt.Errorf("unexpected craft_native_proposals content CHECK")
	}
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA writable_schema = ON"); err != nil {
		return err
	}
	defer func() { _, _ = tx.ExecContext(context.Background(), "PRAGMA writable_schema = OFF") }()
	result, err := tx.ExecContext(ctx, `UPDATE sqlite_master SET sql=? WHERE type='table' AND name='craft_native_proposals' AND sql=?`, strings.Replace(ddl, old, widened, 1), ddl)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("expected one craft_native_proposals schema update, got %d (%v)", n, err)
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA schema_version = %d", version+1))
	return err
}
