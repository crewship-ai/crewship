package backupplan

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
)

// A newer Crewship can add a migration stamped below this binary's newest
// version (an out-of-order "gap" migration). A bundle that lists it is
// refused by restore, so the console must not label it "direct" even though
// its highest version is one this binary knows.
func TestRestorableLabel_SchemaGapMigration(t *testing.T) {
	versions := database.KnownMigrationVersions()
	if len(versions) < 2 {
		t.Fatalf("the migration registry has %d version(s); the test needs at least two", len(versions))
	}
	known := make(map[int]bool, len(versions))
	for _, v := range versions {
		known[v] = true
	}
	top := versions[len(versions)-1]
	gap := 0
	for v := top - 1; v > versions[0]; v-- {
		if !known[v] && len(database.UnknownVersions([]int{v})) == 1 {
			gap = v
			break
		}
	}
	if gap == 0 {
		t.Fatal("no unknown version below the newest one")
	}
	if got := restorable(backup.FormatVersion, []int{versions[0], gap, top}); got == nil || *got != "unsupported" {
		t.Fatalf("gap migration %d below newest %d: %v want unsupported", gap, top, got)
	}
	if got := restorable(backup.FormatVersion, versions); got == nil || *got != "direct" {
		t.Fatalf("exactly the known set: %v want direct", got)
	}
}
