// Package featureflags gives non-HTTP code (background jobs, journal
// emit call sites) a way to read the same two-tier feature flag state
// the REST surface in internal/api/feature_flags_handler.go exposes,
// without importing the api package.
package featureflags

import (
	"context"
	"database/sql"
)

// AgentHumanInbox controls the workspace human inbox and source receipts.
const AgentHumanInbox = "agent_human_inbox"

// IsEnabled resolves key's effective value for workspaceID: a
// per-workspace override (feature_flag_overrides) wins over the flag's
// instance-wide default (feature_flags.enabled). A flag key with no
// matching row resolves to false — an undefined flag is off, not an
// error, since callers gate optional behavior on this and shouldn't
// have to special-case "not yet created".
//
// Mirrors the LEFT JOIN FeatureFlagHandler.List uses in
// internal/api/feature_flags_handler.go.
func IsEnabled(ctx context.Context, db *sql.DB, workspaceID, key string) (bool, error) {
	return IsEnabledWith(ctx, db, workspaceID, key)
}

// RowQuerier is satisfied by *sql.DB and *sql.Tx.
type RowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// IsEnabledWith is IsEnabled through any row querier, so a caller can read
// the flag inside the transaction whose decision it gates.
func IsEnabledWith(ctx context.Context, db RowQuerier, workspaceID, key string) (bool, error) {
	var enabledInt int
	var overrideNull sql.NullInt64
	err := db.QueryRowContext(ctx, `
		SELECT f.enabled, o.enabled
		FROM feature_flags f
		LEFT JOIN feature_flag_overrides o
		  ON o.flag_id = f.id AND o.workspace_id = ?
		WHERE f.key = ?`, workspaceID, key,
	).Scan(&enabledInt, &overrideNull)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if overrideNull.Valid {
		return overrideNull.Int64 != 0, nil
	}
	return enabledInt != 0, nil
}

// IsChosenOnWith reports whether the workspace itself turned key on. The
// flag's instance default never counts, on or off, and neither does an
// override of a flag that no longer exists.
func IsChosenOnWith(ctx context.Context, db RowQuerier, workspaceID, key string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM feature_flags f
		JOIN feature_flag_overrides o ON o.flag_id = f.id AND o.workspace_id = ?
		WHERE f.key = ? AND o.enabled <> 0`, workspaceID, key,
	).Scan(&n)
	return err == nil && n > 0, err
}

// HasOverrideWith reports whether the workspace has its own value for key, on
// or off, instead of the instance default.
func HasOverrideWith(ctx context.Context, db RowQuerier, workspaceID, key string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM feature_flags f
		JOIN feature_flag_overrides o
		  ON o.flag_id = f.id AND o.workspace_id = ?
		WHERE f.key = ? AND o.enabled IS NOT NULL`, workspaceID, key,
	).Scan(&n)
	return n > 0, err
}

// IsEnabledDefaultOnWith resolves key as on unless the workspace has an
// explicit override; the override (on or off) still wins. It is for a flag
// whose instance default another, stronger switch has already turned on, so
// a workspace administrator can still turn it off for one workspace.
func IsEnabledDefaultOnWith(ctx context.Context, db RowQuerier, workspaceID, key string) (bool, error) {
	var overrideNull sql.NullInt64
	err := db.QueryRowContext(ctx, `
		SELECT o.enabled
		FROM feature_flags f
		JOIN feature_flag_overrides o
		  ON o.flag_id = f.id AND o.workspace_id = ?
		WHERE f.key = ?`, workspaceID, key,
	).Scan(&overrideNull)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !overrideNull.Valid || overrideNull.Int64 != 0, nil
}
