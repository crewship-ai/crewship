package database

import (
	"context"
	"database/sql"
	"sort"
)

// BundleSchemaGap is how the migration versions a backup bundle recorded
// compare with what a target database has applied. Each list is ascending
// and without duplicates; all three empty means the target can take the
// bundle's rows.
type BundleSchemaGap struct {
	// Unknown are versions this binary does not declare (superseded versions
	// a declared migration adopts count as declared): a newer or differently
	// built Crewship wrote the bundle, and only upgrading helps.
	Unknown []int
	// Missing are declared foreground migrations the target has not applied.
	// For a superseded bundle version this is the declared migration that
	// adopts it. Migrate applies these at boot, so a running server that
	// lacks one has not finished starting.
	Missing []int
	// PendingPostDeploy are declared post-deployment migrations the target
	// has not applied yet. The background runner applies them after start;
	// the restore can run once it has finished.
	PendingPostDeploy []int
}

// OK reports whether nothing stands between the bundle and the target.
func (g BundleSchemaGap) OK() bool {
	return len(g.Unknown) == 0 && len(g.Missing) == 0 && len(g.PendingPostDeploy) == 0
}

// CompareBundleSchema decides whether a target whose _migrations ledger holds
// applied can take rows from a bundle that recorded bundleVersions. It is the
// one rule both the restore gate and the restore checks use.
//
// A superseded version (see supersededMigrationVersions) is satisfied when
// the target applied it or the declared migration that adopts it: the pilot
// ledger rows stay on the databases that ran the pilot, and every other
// database reaches the same schema through the adopting migration.
func CompareBundleSchema(bundleVersions, applied []int) BundleSchemaGap {
	return compareBundleSchema(bundleVersions, applied, migrations, supersededMigrationVersions)
}

func compareBundleSchema(bundleVersions, applied []int, registry []migration, superseded map[int]string) BundleSchemaGap {
	appliedSet := make(map[int]bool, len(applied))
	for _, v := range applied {
		appliedSet[v] = true
	}
	byVersion := make(map[int]migration, len(registry))
	byName := make(map[string]migration, len(registry))
	for _, m := range registry {
		byVersion[m.version] = m
		byName[m.name] = m
	}
	unknown, missing, pending := map[int]bool{}, map[int]bool{}, map[int]bool{}
	for _, v := range bundleVersions {
		if appliedSet[v] {
			continue
		}
		m, declared := byVersion[v]
		if !declared {
			name, isSuperseded := superseded[v]
			adopter, adopted := byName[name]
			if !isSuperseded || !adopted {
				unknown[v] = true
				continue
			}
			if appliedSet[adopter.version] {
				continue
			}
			m = adopter
		}
		if m.postDeploy {
			pending[m.version] = true
		} else {
			missing[m.version] = true
		}
	}
	return BundleSchemaGap{Unknown: sortedSet(unknown), Missing: sortedSet(missing), PendingPostDeploy: sortedSet(pending)}
}

func sortedSet(s map[int]bool) []int {
	if len(s) == 0 {
		return nil
	}
	out := make([]int, 0, len(s))
	for v := range s {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// MigrationName returns the name this binary declares for version, or ""
// when it declares none.
func MigrationName(version int) string {
	for _, m := range migrations {
		if m.version == version {
			return m.name
		}
	}
	return ""
}

// ReadAppliedMigrationVersions reads every version in the _migrations ledger,
// ascending. A database without the ledger returns (nil, nil). Unlike a
// best-effort read, any query or scan error is returned: callers decide from
// this list what a restore may skip, and a short list read as complete would
// skip work silently.
func ReadAppliedMigrationVersions(ctx context.Context, db *sql.DB) ([]int, error) {
	versions, _, err := appliedMigrationVersions(ctx, db)
	return versions, err
}
