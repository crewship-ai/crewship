//go:build !clionly

package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// #1645 asked that doctor's migration warning be able to "name both sides".
// It could not name even one: the expected version was a hand-bumped
// constant that stopped being bumped at v85, roughly eighty migrations ago.
// Every healthy install was therefore told its schema was "newer than the CLI
// knows about" — the exact false alarm that makes a real one unreadable.
//
// The expectation has to be derived from the migration registry compiled into
// this same binary, so it cannot go stale again.
func TestCheckDBMigrationVersion_ExpectsWhatThisBinaryCanApply(t *testing.T) {
	dd := tempDataDir(t)
	ctx := context.Background()

	db, err := sql.Open("sqlite", dd.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE _migrations (version INTEGER)"); err != nil {
		t.Fatal(err)
	}
	setVersion := func(v int) {
		t.Helper()
		if _, err := db.Exec("DELETE FROM _migrations"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO _migrations (version) VALUES (?)", v); err != nil {
			t.Fatal(err)
		}
	}

	latest := database.MaxKnownMigrationVersion()
	if latest <= 85 {
		t.Fatalf("MaxKnownMigrationVersion()=%d — at or below the stale hard-coded 85, so this test could not distinguish the bug from the fix", latest)
	}

	// A DB migrated by THIS binary is up to date, and must say so. "Migrated
	// by this binary" means every version it declares is in the ledger: the
	// ledger is a set, and the highest version alone no longer passes (see
	// TestCheckDBMigrationVersion_ReadsTheLedgerAsASet).
	setLedger(t, db, database.KnownMigrationVersions())
	r := checkDBMigrationVersion(ctx)
	if r.status != "PASS" {
		t.Errorf("a DB at the binary's own latest (v%d) reported %s: %+v", latest, r.status, r)
	}
	if !strings.Contains(r.detail, fmt.Sprintf("v%d (latest)", latest)) {
		t.Errorf("detail %q does not name v%d as latest", r.detail, latest)
	}

	// One past it is genuinely a newer server having migrated the DB.
	setVersion(latest + 1)
	r = checkDBMigrationVersion(ctx)
	if r.status != "WARN" || !strings.Contains(r.detail, "newer than CLI knows about") {
		t.Errorf("a DB one past the binary's ceiling should warn: %+v", r)
	}
	// And the warning must name the CLI's side of the comparison, not just
	// the DB's — that is the "both sides" the issue asked for.
	if !strings.Contains(r.detail, fmt.Sprintf("v%d", latest)) {
		t.Errorf("detail %q does not name the version this CLI expects (v%d)", r.detail, latest)
	}
}

// setLedger replaces the ledger with exactly the given versions.
func setLedger(t *testing.T, db *sql.DB, versions []int) {
	t.Helper()
	if _, err := db.Exec("DELETE FROM _migrations"); err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		if _, err := db.Exec("INSERT INTO _migrations (version) VALUES (?)", v); err != nil {
			t.Fatal(err)
		}
	}
}

// Timestamped migrations merge out of order, so the highest applied version
// says nothing about the ones below it. A database that is missing a
// back-dated migration is NOT current, and one that carries a migration this
// CLI has never heard of IS newer, even when MAX(version) equals the CLI's own.
func TestCheckDBMigrationVersion_ReadsTheLedgerAsASet(t *testing.T) {
	dd := tempDataDir(t)
	ctx := context.Background()

	db, err := sql.Open("sqlite", dd.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE _migrations (version INTEGER)"); err != nil {
		t.Fatal(err)
	}
	known := database.KnownMigrationVersions()
	if len(known) < 3 {
		t.Fatalf("registry has %d migrations — too few to build a gap", len(known))
	}
	latest := known[len(known)-1]
	gap := known[len(known)-2]

	// Missing one migration below the max: pending, not latest.
	withoutGap := make([]int, 0, len(known))
	for _, v := range known {
		if v != gap {
			withoutGap = append(withoutGap, v)
		}
	}
	setLedger(t, db, withoutGap)
	r := checkDBMigrationVersion(ctx)
	if r.status != "WARN" || !strings.Contains(r.detail, "1 migration(s) pending") || strings.Contains(r.detail, "(latest)") {
		t.Errorf("a ledger missing v%d below the max must warn as pending: %+v", gap, r)
	}

	// Every known migration plus one unknown version below the max: newer.
	// Consecutive stamps and superseded versions are both known.
	unknown := latest - 1
	for unknown > known[0] && len(database.UnknownVersions([]int{unknown})) == 0 {
		unknown--
	}
	if unknown <= known[0] {
		t.Fatal("no unknown migration below the maximum")
	}
	setLedger(t, db, append(append([]int{}, known...), unknown))
	r = checkDBMigrationVersion(ctx)
	if r.status != "WARN" || !strings.Contains(r.detail, "newer than CLI knows about") || !strings.Contains(r.detail, fmt.Sprintf("v%d", unknown)) {
		t.Errorf("an unknown applied v%d below the max must warn as newer and name it: %+v", unknown, r)
	}
}
