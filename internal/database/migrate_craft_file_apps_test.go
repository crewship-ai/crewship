package database

import (
	"context"
	"strings"
	"testing"
)

// The migrated schema admits the file applications in every Craft table, and still refuses an
// id that is not an application's shape.
func TestCraftFileApps_WidensEveryCheck(t *testing.T) {
	t.Parallel()
	db := openMigratedTestSQL(t)
	ctx := context.Background()
	for _, w := range craftFileAppsWidenings {
		var createSQL string
		if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, w.table).Scan(&createSQL); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(createSQL, w.old) || !strings.Contains(createSQL, w.new) {
			t.Fatalf("%s was not widened:\n%s", w.table, createSQL)
		}
	}
	const insert = `INSERT INTO craft_application_settings(subject,desired,updated_at) VALUES(?,'enabled','2026-12-08T00:00:00Z')`
	for _, good := range []string{"pdfcraft", "cadcraft", "figcraft", "deckcraft", "agents"} {
		if _, err := db.ExecContext(ctx, insert, good); err != nil {
			t.Fatalf("%s refused as a settings subject: %v", good, err)
		}
	}
	for _, bad := range []string{"PDFCRAFT", "craft", "pdf", "pdf-craft", "x" + strings.Repeat("a", 40) + "craft"} {
		_, err := db.ExecContext(ctx, insert, bad)
		if err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("%q admitted as a settings subject: %v", bad, err)
		}
	}
}

// Re-running the migration on a widened schema changes nothing.
func TestCraftFileApps_Idempotent(t *testing.T) {
	t.Parallel()
	db := openMigratedTestSQL(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrationCraftFileApps(context.Background(), tx, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var integrity string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q, %v", integrity, err)
	}
}
