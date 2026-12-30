package database

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// SnapshotCLITokens says what a restored snapshot did to the CLI tokens in it.
type SnapshotCLITokens struct {
	Kept    int    // active in the snapshot and, unchanged, in the replaced database
	Revoked int    // every other token that the snapshot held as not revoked
	Warning string // why no token could be kept, when that is the reason
}

// snapshotCLIToken is everything that decides who a token is and what it may do.
// Two equal values are the same token with the same reach.
type snapshotCLIToken struct {
	id, user, hash, created, tier string
	expires, scopes               sql.NullString
}

// activeCLITokens reads the tokens that work in the database at path: not
// revoked, not expired, of an account that exists and is not suspended.
// A column added by a later known migration counts as its default, because that
// is how an older binary treats the row. An unknown schema is not guessed at.
func activeCLITokens(path string, now time.Time) (map[string]snapshotCLIToken, error) {
	// Opening a missing file would create it.
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tokenColumns, err := columnSet(db, "cli_tokens")
	if err != nil {
		return nil, err
	}
	userColumns, err := columnSet(db, "users")
	if err != nil {
		return nil, err
	}
	if !knownCLITokenColumns(tokenColumns) {
		return nil, errors.New("cli_tokens has columns this version does not know")
	}
	if !userColumns["id"] {
		return nil, errors.New("users has no column id")
	}
	for _, table := range []string{"cli_tokens", "users"} {
		var found string
		if err := db.QueryRow(`PRAGMA integrity_check('` + table + `')`).Scan(&found); err != nil { // nosemgrep: gosql-sqli — table names are constants
			return nil, fmt.Errorf("check %s: %w", table, err)
		}
		if found != "ok" {
			return nil, fmt.Errorf("%s is damaged: %s", table, found)
		}
	}
	column := func(name, missing string) string {
		if tokenColumns[name] {
			return "CAST(t." + name + " AS TEXT)"
		}
		return missing
	}
	query := `SELECT CAST(t.id AS TEXT),CAST(t.user_id AS TEXT),CAST(t.token_hash AS TEXT),CAST(t.created_at AS TEXT),` +
		column("tier", "'STANDARD'") + `,` + column("expires_at", "NULL") + `,` + column("scopes", "NULL") +
		` FROM cli_tokens t JOIN users u ON u.id=t.user_id WHERE t.revoked_at IS NULL`
	if userColumns["suspended_at"] {
		query += ` AND u.suspended_at IS NULL`
	}
	rows, err := db.Query(query) // nosemgrep: gosql-sqli — column names are constants
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := map[string]snapshotCLIToken{}
	for rows.Next() {
		var t snapshotCLIToken
		if err := rows.Scan(&t.id, &t.user, &t.hash, &t.created, &t.tier, &t.expires, &t.scopes); err != nil {
			return nil, err
		}
		if t.expires.Valid {
			// The same reading as at sign-in: an expiry nobody can read is no expiry to trust.
			expiry, err := time.Parse(time.RFC3339, t.expires.String)
			if err != nil || !now.Before(expiry) {
				continue
			}
		}
		active[t.id] = t
	}
	// Half a list proves nothing.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return active, nil
}

// knownCLITokenColumns reports whether cli_tokens has exactly the columns of one
// of its known schemas: v12, v99 (tier and expiry) or v100 (scopes). A column
// from elsewhere could restrict a token in a way nobody would compare.
func knownCLITokenColumns(columns map[string]bool) bool {
	schema := []string{"id", "user_id", "name", "token_hash", "last_used_at", "revoked_at", "created_at"}
	for _, added := range [][]string{nil, {"tier", "expires_at"}, {"scopes"}} {
		schema = append(schema, added...)
		if len(columns) != len(schema) {
			continue
		}
		known := true
		for _, name := range schema {
			known = known && columns[name]
		}
		return known
	}
	return false
}

func columnSet(db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, table string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

// settleStagedCLITokens revokes, in the staged copy, every token that is not
// provably active and unchanged in the database being replaced. The snapshot
// is older than any revocation made after it, so on its own it would bring a
// revoked token back. The records stay. With current unknown, nothing is
// provable and every token is revoked.
func settleStagedCLITokens(path string, current map[string]snapshotCLIToken, now time.Time) (SnapshotCLITokens, error) {
	var result SnapshotCLITokens
	staged, err := sql.Open("sqlite", path)
	if err != nil {
		return result, err
	}
	defer staged.Close()
	staged.SetMaxOpenConns(1)
	columns, err := columnSet(staged, "cli_tokens")
	if err != nil {
		return result, fmt.Errorf("find CLI tokens: %w", err)
	}
	if len(columns) == 0 {
		return result, nil // a snapshot from before CLI tokens
	}
	keep := map[string]bool{}
	if len(current) > 0 {
		stored, err := activeCLITokens(path, now)
		if err != nil {
			result.Warning = unprovenCLITokens("snapshot", err)
		} else {
			for id, token := range stored {
				if live, ok := current[id]; ok && live == token {
					keep[id] = true
				}
			}
		}
	}
	tx, err := staged.Begin()
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.Query(`SELECT CAST(id AS TEXT) FROM cli_tokens WHERE revoked_at IS NULL`)
	if err != nil {
		return result, fmt.Errorf("list CLI tokens: %w", err)
	}
	var end []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return result, err
		}
		if !keep[id] {
			end = append(end, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return result, err
	}
	stamp := tsformat.Format(now)
	for _, id := range end {
		if _, err := tx.Exec(`UPDATE cli_tokens SET revoked_at=? WHERE CAST(id AS TEXT)=? AND revoked_at IS NULL`, stamp, id); err != nil {
			return result, fmt.Errorf("revoke CLI tokens: %w", err)
		}
	}
	var left int
	if err := tx.QueryRow(`SELECT count(*) FROM cli_tokens WHERE revoked_at IS NULL`).Scan(&left); err != nil {
		return result, err
	}
	if left != len(keep) {
		return result, fmt.Errorf("revoke CLI tokens: %d are still active, %d expected", left, len(keep))
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("revoke CLI tokens: %w", err)
	}
	if _, err := staged.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return result, fmt.Errorf("checkpoint staged db: %w", err)
	}
	result.Kept, result.Revoked = left, len(end)
	return result, staged.Close()
}

// unprovenCLITokens is the warning for a database whose tokens could not be read.
func unprovenCLITokens(which string, err error) string {
	return "the CLI tokens of the " + which + " could not be checked (" + strings.TrimSpace(err.Error()) + "), so every CLI token in the snapshot was revoked"
}
