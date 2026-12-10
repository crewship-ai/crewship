package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
)

// migrationCraftFileApps lets the Craft document tables hold the file applications (PDF, CAD,
// FigCraft, internal/craftapps/registry.go). Four tables named Word and Sheet in a CHECK. A
// rebuild of craft_native_documents or artifact_version_heads would cascade into their children
// (migrations run with foreign keys on), so the CHECK text is widened in place, the way
// notify_taxonomy widened user_notification_prefs: sqlite_master is rewritten under
// writable_schema and schema_version is bumped. Widening never invalidates a stored row.
//
// The new CHECK admits the shape of an application id (lower-case letters and digits ending in
// "craft"), not a list: the registry in Go decides which applications exist, and a later
// application needs no migration. Each rewrite is matched verbatim, so a table that was already
// widened, or that diverged, is left alone.
func migrationCraftFileApps(ctx context.Context, tx *sql.Tx, logger *slog.Logger) error {
	changed := 0
	for _, w := range craftFileAppsWidenings {
		createSQL, err := tableCreateSQL(ctx, tx, w.table)
		if err != nil {
			return fmt.Errorf("read %s schema: %w", w.table, err)
		}
		if createSQL == "" || !strings.Contains(createSQL, w.old) {
			continue
		}
		if strings.Count(createSQL, w.old) != 1 {
			return fmt.Errorf("%s: the CHECK to widen appears more than once", w.table)
		}
		if changed == 0 {
			if _, err := tx.ExecContext(ctx, `PRAGMA writable_schema = ON`); err != nil {
				return fmt.Errorf("enable writable_schema: %w", err)
			}
			defer func() { _, _ = tx.ExecContext(ctx, `PRAGMA writable_schema = OFF`) }()
		}
		res, err := tx.ExecContext(ctx, `UPDATE sqlite_master SET sql = replace(sql, ?, ?) WHERE type='table' AND name=?`, w.old, w.new, w.table)
		if err != nil {
			return fmt.Errorf("widen %s CHECK: %w", w.table, err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("expected to rewrite exactly 1 sqlite_master row for %s, rewrote %d (%v)", w.table, n, err)
		}
		changed++
	}
	if changed == 0 {
		return nil
	}
	var schemaVersion int
	if err := tx.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&schemaVersion); err != nil {
		return fmt.Errorf("read schema_version: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA schema_version = %d`, schemaVersion+1)); err != nil {
		return fmt.Errorf("bump schema_version: %w", err)
	}
	if logger != nil {
		logger.Info("widened the Craft application CHECKs to the application id shape", "tables", changed)
	}
	return nil
}

// craftApplicationShape is the SQL shape of a Craft application id in column col: lower-case
// letters and digits ending in "craft", 6 to 32 characters (craftapps.IsApplication decides).
func craftApplicationShape(col string) string {
	return "(" + col + " GLOB '[a-z]*craft' AND length(" + col + ") BETWEEN 6 AND 32 AND " + col + " NOT GLOB '*[^a-z0-9]*')"
}

var craftFileAppsWidenings = []struct{ table, old, new string }{
	{"craft_native_documents", "CHECK(application_id IN ('wordcraft','gridcraft'))", "CHECK" + craftApplicationShape("application_id")},
	{"craft_native_proposals", "CHECK(application_id IN ('wordcraft','gridcraft'))", "CHECK" + craftApplicationShape("application_id")},
	{"craft_application_settings", "CHECK(subject IN ('wordcraft','gridcraft','agents'))", "CHECK(subject='agents' OR " + craftApplicationShape("subject") + ")"},
	{"artifact_version_heads", "CHECK(content_type IN ('artifact_project','wordcraft','gridcraft','design'))", "CHECK(content_type IN ('artifact_project','design') OR " + craftApplicationShape("content_type") + ")"},
}
