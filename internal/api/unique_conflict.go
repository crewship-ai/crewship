package api

import (
	"errors"
	"strings"

	"modernc.org/sqlite"
)

// sqliteConstraintUnique is SQLITE_CONSTRAINT_UNIQUE, the extended result
// code SQLite returns for a UNIQUE column, table constraint or unique index.
// A PRIMARY KEY collision is a different code (SQLITE_CONSTRAINT_PRIMARYKEY,
// 1555) and never matches.
const sqliteConstraintUnique = 2067

// Machine codes for the 409 a create or rename returns when a concurrent
// or earlier write already holds the slug (#2862 code convention).
const (
	errCodeWorkspaceSlugTaken = "workspace_slug_taken"
	errCodeProjectSlugTaken   = "project_slug_taken"
)

// isUniqueViolationOn reports whether err is SQLite's UNIQUE failure on
// exactly the given constraint columns, written as SQLite names them
// ("table.column"), in constraint order.
//
// A handler uses it to turn a lost race on one known constraint into a 409
// without also hiding unrelated failures: a different UNIQUE constraint, a
// NOT NULL or foreign-key violation, a busy database or a closed handle
// stays a 500. SQLite names the indexed columns, never the index, so a
// two-column UNIQUE(workspace_id, slug) reads
// "UNIQUE constraint failed: projects.workspace_id, projects.slug".
func isUniqueViolationOn(err error, columns ...string) bool {
	if err == nil || len(columns) == 0 {
		return false
	}
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != sqliteConstraintUnique {
		return false
	}
	msg := sqliteErr.Error()
	want := "UNIQUE constraint failed: " + strings.Join(columns, ", ")
	i := strings.Index(msg, want)
	if i < 0 {
		return false
	}
	// The column list must end here: "projects.slug" must not match a
	// longer list or a column whose name merely starts with "slug".
	rest := msg[i+len(want):]
	if rest == "" {
		return true
	}
	switch c := rest[0]; {
	case c == ',' || c == '_' || c == '.',
		c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return false
	}
	return true
}
