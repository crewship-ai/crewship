package database

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// The ledger is a set, not a high-water mark.
//
// Migration versions are timestamps, and a branch that was cut before a later
// migration merged can land with a LOWER stamp than one already shipped. That
// happened in real nightlies (20261208130850, 20261208160057, 20261209075941
// and 20261209091500 shipped after 20261209210437). applyRegistry already
// applies by set membership, so every check that decides "is anything pending"
// or "is this database newer than me" has to use the same set logic. A check
// that compares only MAX(version) misses the gaps in both directions:
//
//   - an upgrade that only adds back-dated migrations looks like "nothing
//     pending", so the pre-migration snapshot is skipped while Migrate still
//     changes the schema;
//   - a downgrade to a build that lacks those migrations looks like "same
//     schema", so the older binary boots against tables it does not know.

// appliedMigrationVersions reads every version recorded in _migrations,
// ascending. A database without the ledger returns (nil, false, nil). Only the
// version column is read, so a hand-built ledger that has no name column (some
// tests and very old databases) still answers.
func appliedMigrationVersions(ctx context.Context, db *sql.DB) (versions []int, hasLedger bool, err error) {
	var present int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = '_migrations'`,
	).Scan(&present); err != nil {
		return nil, false, fmt.Errorf("look for _migrations: %w", err)
	}
	if present == 0 {
		return nil, false, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT version FROM _migrations ORDER BY version ASC`)
	if err != nil {
		return nil, true, fmt.Errorf("read _migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, true, fmt.Errorf("scan _migrations row: %w", err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, true, fmt.Errorf("read _migrations: %w", err)
	}
	return versions, true, nil
}

// supersededMigrationVersions are versions this binary does not declare but
// that real databases legitimately carry, because a declared migration adopts
// the schema they recorded. Each maps to the name of the declared migration
// that adopts it. They count as known: a ledger or a bundle manifest holding
// them was not written by a newer build.
//
//   - 20261027100940 / 20261027101000: the preview pilot of artifact project
//     comments and run consents, adopted by 20261027175100 and 20261027175101
//     (see their headers and TestArtifactProjectMigrationsAdoptOriginalPilot…).
//   - 20261211000117: workspace_member_removals under the number it had before
//     #5846 renumbered it past main's newest migration. Only development
//     databases ran it; 20261213064500 is IF NOT EXISTS and adopts that schema.
//
// Add an entry only together with the migration that adopts the version.
var supersededMigrationVersions = map[int]string{
	20261027100940: "artifact_project_comments",
	20261027101000: "artifact_project_run_consents",
	20261211000117: "workspace_member_removals",
}

// knownMigrationVersionSet is every version in this binary's registry,
// post-deployment entries included, plus the superseded versions a declared
// migration adopts.
func knownMigrationVersionSet() map[int]bool {
	known := make(map[int]bool, len(migrations)+len(supersededMigrationVersions))
	for _, m := range migrations {
		known[m.version] = true
	}
	for v := range supersededMigrationVersions {
		known[v] = true
	}
	return known
}

// KnownMigrationVersions returns every migration version this binary
// declares, ascending, post-deployment entries included. A database whose
// ledger holds exactly these versions is fully migrated.
func KnownMigrationVersions() []int {
	out := make([]int, 0, len(migrations))
	for _, m := range migrations {
		out = append(out, m.version)
	}
	sort.Ints(out)
	return out
}

// UnknownVersions returns the versions in the given list that this binary's
// registry does not declare (superseded versions a declared migration adopts
// count as declared), ascending and without duplicates. It is the
// check for a manifest's recorded schema_migration_versions: any result means
// the bundle was written by a Crewship that ran migrations this binary has
// never heard of, even when the highest version is not above this binary's.
func UnknownVersions(versions []int) []int {
	known := knownMigrationVersionSet()
	seen := make(map[int]bool, len(versions))
	var out []int
	for _, v := range versions {
		if known[v] || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// UnknownAppliedVersions returns the versions recorded in the database's
// _migrations ledger that this binary's registry does not declare, ascending.
// A database without a ledger has none. A read error is returned, never
// treated as "nothing unknown": callers use this to refuse running against a
// newer schema, and a guard that passes on a failed read is no guard.
func UnknownAppliedVersions(ctx context.Context, db *sql.DB) ([]int, error) {
	applied, _, err := appliedMigrationVersions(ctx, db)
	if err != nil {
		return nil, err
	}
	return UnknownVersions(applied), nil
}

// formatVersionList renders versions as "v1, v2, v3", eliding the middle of a
// long list so an error message stays readable.
func formatVersionList(versions []int) string {
	const limit = 8
	parts := make([]string, 0, len(versions))
	for i, v := range versions {
		if i == limit && len(versions) > limit {
			parts = append(parts, fmt.Sprintf("and %d more", len(versions)-limit))
			break
		}
		parts = append(parts, fmt.Sprintf("v%d", v))
	}
	return strings.Join(parts, ", ")
}
