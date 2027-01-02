//go:build !clionly

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// An upgrade that adds only migrations stamped below the database's highest
// version used to look current to openLocalDB, which then ran Migrate and
// applied them without the pre-migration snapshot and the secrets bootstrap.
// A missing migration below the max is pending like any other.
func TestOpenLocalDB_RefusesAGapBelowTheMax(t *testing.T) {
	dd := tempDataDir(t)
	installMigratedDB(t, dd)
	ctx := context.Background()

	known := database.KnownMigrationVersions()
	gap := known[len(known)-3]
	db, err := database.Open(dd.DatabaseURL())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.DB.ExecContext(ctx, `DELETE FROM _migrations WHERE version = ?`, gap); err != nil {
		t.Fatalf("open the gap: %v", err)
	}
	from, _, pending, err := database.PendingMigrations(ctx, db.DB)
	if err != nil || from != database.MaxKnownMigrationVersion() || pending != 1 {
		t.Fatalf("fixture: from=v%d pending=%d err=%v; want the max with only the gap pending", from, pending, err)
	}
	db.Close()

	if _, err := openLocalDB(ctx); err == nil || !strings.Contains(err.Error(), "1 migration(s) pending") {
		t.Fatalf("openLocalDB with v%d missing below the max: %v; want a refusal naming 1 pending migration", gap, err)
	}

	db2, err := database.Open(dd.DatabaseURL())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	if _, _, pending, err := database.PendingMigrations(ctx, db2.DB); err != nil || pending != 1 {
		t.Fatalf("the refusal applied something: pending=%d err=%v", pending, err)
	}
}
