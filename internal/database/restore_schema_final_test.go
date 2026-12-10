package database

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
)

func TestCompareBundleSchema(t *testing.T) {
	registry := []migration{
		{version: 100, name: "first"},
		{version: 200, name: "adopts_pilot"},
		{version: 300, name: "background", postDeploy: true},
		{version: 400, name: "adopts_background_pilot", postDeploy: true},
	}
	superseded := map[int]string{150: "adopts_pilot", 350: "adopts_background_pilot", 160: "never_declared"}
	for _, tc := range []struct {
		name                     string
		bundle, applied          []int
		unknown, missing, posted []int
	}{
		{name: "same ledger", bundle: []int{100, 200}, applied: []int{100, 200, 300}},
		{name: "target newer", bundle: []int{100}, applied: []int{100, 200}},
		{name: "pilot satisfied by its adopter", bundle: []int{100, 150, 200}, applied: []int{100, 200}},
		{name: "pilot applied on both", bundle: []int{150}, applied: []int{150}},
		{name: "pilot whose adopter is missing", bundle: []int{150}, applied: []int{100}, missing: []int{200}},
		{name: "foreground missing", bundle: []int{100, 200}, applied: []int{100}, missing: []int{200}},
		{name: "post-deploy still running", bundle: []int{100, 300}, applied: []int{100}, posted: []int{300}},
		{name: "post-deploy pilot", bundle: []int{350}, applied: nil, posted: []int{400}},
		{name: "unknown version", bundle: []int{100, 999}, applied: []int{100}, unknown: []int{999}},
		{name: "superseded without a declared adopter", bundle: []int{160}, applied: []int{100}, unknown: []int{160}},
		{name: "duplicates collapse", bundle: []int{999, 999, 200, 200}, applied: nil, unknown: []int{999}, missing: []int{200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gap := compareBundleSchema(tc.bundle, tc.applied, registry, superseded)
			if !slices.Equal(gap.Unknown, tc.unknown) || !slices.Equal(gap.Missing, tc.missing) || !slices.Equal(gap.PendingPostDeploy, tc.posted) {
				t.Fatalf("gap = %+v, want unknown %v missing %v post-deploy %v", gap, tc.unknown, tc.missing, tc.posted)
			}
			if want := len(tc.unknown)+len(tc.missing)+len(tc.posted) == 0; gap.OK() != want {
				t.Fatalf("OK() = %v, want %v", gap.OK(), want)
			}
		})
	}
}

// The real registry: the preview pilot versions are satisfied by the
// migrations that adopt them.
func TestCompareBundleSchema_RealPilotVersions(t *testing.T) {
	for pilot, name := range supersededMigrationVersions {
		adopter := 0
		for _, m := range migrations {
			if m.name == name {
				adopter = m.version
			}
		}
		if adopter == 0 {
			t.Fatalf("superseded v%d names %q, which the registry does not declare", pilot, name)
		}
		if gap := CompareBundleSchema([]int{pilot, adopter}, []int{adopter}); !gap.OK() {
			t.Errorf("pilot v%d with adopter v%d applied: gap %+v", pilot, adopter, gap)
		}
		if gap := CompareBundleSchema([]int{pilot}, nil); !slices.Equal(gap.Missing, []int{adopter}) {
			t.Errorf("pilot v%d without its adopter: gap %+v, want missing v%d", pilot, gap, adopter)
		}
		if MigrationName(adopter) != name {
			t.Errorf("MigrationName(%d) = %q, want %q", adopter, MigrationName(adopter), name)
		}
	}
}

func TestReadAppliedMigrationVersions_ReturnsErrors(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if got, err := ReadAppliedMigrationVersions(ctx, db); err != nil || got != nil {
		t.Fatalf("no ledger: %v, %v; want nil, nil", got, err)
	}
	if _, err := db.Exec(`CREATE TABLE _migrations (v INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAppliedMigrationVersions(ctx, db); err == nil {
		t.Fatalf("an unreadable ledger answered %v without an error", got)
	}
}
