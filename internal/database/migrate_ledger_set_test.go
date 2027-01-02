package database

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// unknownBelowMax returns a version that is not in the registry and sits
// below its highest version: the shape a newer build's back-dated migration
// has in an older binary's eyes.
func unknownBelowMax(t *testing.T) int {
	t.Helper()
	known := KnownMigrationVersions()
	if len(known) < 2 {
		t.Fatalf("registry has %d migrations — too few for a gap", len(known))
	}
	// Adjacent timestamps can be consecutive. Skip adopted versions too,
	// without using UnknownVersions to choose its own test input.
	registered := knownMigrationVersionSet()
	for v := known[len(known)-1] - 1; v > known[0]; v-- {
		if !registered[v] {
			return v
		}
	}
	t.Fatal("no unknown migration below the maximum")
	return 0
}

func TestUnknownVersions(t *testing.T) {
	known := KnownMigrationVersions()
	gap := unknownBelowMax(t)
	future := MaxKnownMigrationVersion() + 1
	got := UnknownVersions([]int{future, known[0], gap, gap, known[len(known)-1]})
	if want := []int{gap, future}; !reflect.DeepEqual(got, want) {
		t.Fatalf("UnknownVersions = %v, want %v", got, want)
	}
	if got := UnknownVersions(known); len(got) != 0 {
		t.Fatalf("the registry's own versions reported unknown: %v", got)
	}
	if got := UnknownVersions(nil); len(got) != 0 {
		t.Fatalf("nil input: %v", got)
	}
}

// Timestamped migrations merge out of order: nightly r237801 carried four
// migrations stamped below r237501's highest. A database migrated by the
// newer build has the SAME max as the older binary knows, so a MAX-only guard
// let the older binary boot against tables it did not understand. The guard
// must refuse on any unknown applied version and name it.
func TestGuardVersionSkew_RefusesUnknownVersionBelowMax(t *testing.T) {
	ctx := context.Background()
	db := openMigratedTestDB(t)
	gap := unknownBelowMax(t)

	if err := guardVersionSkew(ctx, db.DB); err != nil {
		t.Fatalf("a database at this binary's own schema was refused: %v", err)
	}
	if got, err := UnknownAppliedVersions(ctx, db.DB); err != nil || len(got) != 0 {
		t.Fatalf("UnknownAppliedVersions on a current database = %v, %v", got, err)
	}

	if _, err := db.Exec(`INSERT INTO _migrations (version, name) VALUES (?, 'from_a_newer_build')`, gap); err != nil {
		t.Fatal(err)
	}
	var maxApplied int
	if err := db.QueryRow(`SELECT MAX(version) FROM _migrations`).Scan(&maxApplied); err != nil {
		t.Fatal(err)
	}
	if maxApplied != MaxKnownMigrationVersion() {
		t.Fatalf("fixture max v%d is not the binary's own max v%d — this would test the old MAX guard", maxApplied, MaxKnownMigrationVersion())
	}

	got, err := UnknownAppliedVersions(ctx, db.DB)
	if err != nil || !reflect.DeepEqual(got, []int{gap}) {
		t.Fatalf("UnknownAppliedVersions = %v, %v; want [%d]", got, err, gap)
	}
	for name, run := range map[string]func() error{
		"guard":   func() error { return guardVersionSkew(ctx, db.DB) },
		"Migrate": func() error { return Migrate(ctx, db.DB, newTestLogger()) },
	} {
		err := run()
		if err == nil {
			t.Fatalf("%s accepted a database carrying unknown migration v%d below the max", name, gap)
		}
		msg := err.Error()
		for _, want := range []string{fmt.Sprintf("v%d", gap), "NEWER", "upgrade", "pre-migrate"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s error does not mention %q: %v", name, want, err)
			}
		}
	}
}

// A read failure must not read as "nothing unknown".
func TestUnknownAppliedVersions_ReportsReadErrors(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "broken.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if got, err := UnknownAppliedVersions(ctx, db); err != nil || len(got) != 0 {
		t.Fatalf("no ledger: got %v, %v; want none and no error", got, err)
	}
	if _, err := db.Exec(`CREATE TABLE _migrations (broken TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := UnknownAppliedVersions(ctx, db); err == nil {
		t.Fatal("an unreadable ledger was reported as holding no unknown versions")
	}
}

// pendingMigrationRange used to count only registry entries above
// MAX(version). Migrate applies by set, so a back-dated migration below the
// max was applied with no snapshot. The count is a set difference now,
// post-deployment entries included.
func TestPendingMigrations_CountsGaps(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "gaps.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE _migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL,
		applied_at TEXT NOT NULL DEFAULT (datetime('now')))`); err != nil {
		t.Fatal(err)
	}
	usePostDeployRegistry(t, []migration{
		{version: 100, name: "back_dated"},
		{version: 200, name: "shipped_first"},
		{version: 300, name: "background", postDeploy: true},
	})
	setLedger := func(versions ...int) {
		t.Helper()
		if _, err := db.Exec(`DELETE FROM _migrations`); err != nil {
			t.Fatal(err)
		}
		for _, v := range versions {
			if _, err := db.Exec(`INSERT INTO _migrations (version, name) VALUES (?, 'x')`, v); err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, tc := range []struct {
		ledger                []int
		from, to, pending, fg int
	}{
		{[]int{200}, 200, 300, 2, 1},           // gap below max + post-deploy
		{[]int{200, 300}, 300, 300, 1, 1},      // only the gap
		{[]int{100, 200}, 200, 300, 1, 0},      // only the post-deploy entry
		{[]int{100, 200, 300}, 300, 300, 0, 0}, // current
	} {
		setLedger(tc.ledger...)
		from, to, pending, err := PendingMigrations(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := []int{from, to, pending}, []int{tc.from, tc.to, tc.pending}; !reflect.DeepEqual(got, want) {
			t.Errorf("ledger %v: PendingMigrations = %v, want %v", tc.ledger, got, want)
		}
		fg, err := PendingForegroundMigrations(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if fg != tc.fg {
			t.Errorf("ledger %v: PendingForegroundMigrations = %d, want %d", tc.ledger, fg, tc.fg)
		}
	}
}

// The upgrade nightly r237501 -> r237801 added only migrations stamped below
// the database's MAX(version). SnapshotBeforeMigrate saw "nothing pending"
// and wrote no .bak, then Migrate applied them. A missing middle ledger row
// must produce a snapshot.
func TestSnapshotBeforeMigrate_GapBelowMax(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "gap.db")
	db := openMigratedTestDBAt(t, dbPath)

	known := KnownMigrationVersions()
	gap := known[len(known)-3]
	if _, err := db.Exec(`DELETE FROM _migrations WHERE version = ?`, gap); err != nil {
		t.Fatal(err)
	}
	from, _, pending, err := PendingMigrations(context.Background(), db.DB)
	if err != nil {
		t.Fatal(err)
	}
	if from != MaxKnownMigrationVersion() || pending != 1 {
		t.Fatalf("fixture: from=v%d pending=%d, want the max v%d with exactly the gap pending", from, pending, MaxKnownMigrationVersion())
	}

	if err := SnapshotBeforeMigrate(context.Background(), db, newTestLogger()); err != nil {
		t.Fatalf("SnapshotBeforeMigrate: %v", err)
	}
	if snaps := listSnapshots(t, dbPath); len(snaps) != 1 {
		t.Fatalf("a pending migration below the max took %d snapshots, want 1: %v", len(snaps), snaps)
	}
}

// Databases from the artifact-project preview pilot carry ledger versions the
// registry no longer declares; the migrations that replaced them adopt that
// schema. Those versions must not read as "migrated by a newer build", and
// each one must name a migration this binary really declares.
func TestSupersededMigrationVersionsAreAdoptedByDeclaredMigrations(t *testing.T) {
	declared := map[int]string{}
	names := map[string]bool{}
	for _, m := range migrations {
		declared[m.version] = m.name
		names[m.name] = true
	}
	for v, adopter := range supersededMigrationVersions {
		if name, ok := declared[v]; ok {
			t.Errorf("v%d is listed as superseded but is declared (%s); drop it from the list", v, name)
		}
		if !names[adopter] {
			t.Errorf("v%d is adopted by %q, which this binary does not declare", v, adopter)
		}
		if got := UnknownVersions([]int{v}); len(got) != 0 {
			t.Errorf("superseded v%d reported unknown", v)
		}
	}
}
