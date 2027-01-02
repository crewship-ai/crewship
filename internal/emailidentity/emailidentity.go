// Package emailidentity is the one rule for finding an account by email
// address. Sign-in, password recovery, provisioning, the instance owner,
// backup restore and the host-side admin commands all resolve an address
// through it, so they cannot disagree about which account an address names.
//
// The rule:
//
//  1. An account whose stored address is exactly the given one (after
//     trimming surrounding space) is the match.
//  2. Otherwise an account whose address equals it without regard to ASCII
//     letter case is the match, but only when exactly one account does.
//  3. Otherwise the address names no account. Two older accounts that differ
//     only in case are Ambiguous, never whichever row sorts first.
//
// Only ASCII letters are folded, in Go (Canonical) and in SQL (lower()), so
// the two always agree: SQLite's built-in lower() folds ASCII only, and the
// unique index idx_users_email_nocase is on lower(email). "É" and "é" are
// different addresses to both.
package emailidentity

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Canonical is the spelling a new account address is stored in: trimmed,
// with ASCII letters lower-cased and every other byte kept as given.
func Canonical(s string) string {
	s = strings.TrimSpace(s)
	b := []byte(s)
	changed := false
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
			changed = true
		}
	}
	if !changed {
		return s
	}
	return string(b)
}

// Querier is satisfied by *sql.DB, *sql.Tx and *sql.Conn.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Result says what an address resolved to.
type Result int

const (
	// None: no account has this address in any letter case.
	None Result = iota
	// Found: exactly one account answers to the address; dest holds it.
	Found
	// Ambiguous: no exact match and more than one account matches without
	// regard to case. The address names nobody, but it is taken: creating
	// another account for it must be refused.
	Ambiguous
)

// Lookup resolves email by the package rule and scans the matching row
// into dest. selectFrom is the query up to and including the FROM clause
// over users (for example "SELECT id, full_name FROM users"); Lookup
// appends the WHERE clause. dest is only meaningful when the result is
// Found.
func Lookup(ctx context.Context, q Querier, selectFrom, email string, dest ...any) (Result, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return None, nil
	}
	err := q.QueryRowContext(ctx, selectFrom+` WHERE email = ?`, email).Scan(dest...)
	if err == nil {
		return Found, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return None, err
	}
	rows, err := q.QueryContext(ctx, selectFrom+` WHERE lower(email) = ? LIMIT 2`, Canonical(email))
	if err != nil {
		return None, err
	}
	defer rows.Close()
	matches := 0
	for rows.Next() {
		matches++
		if matches > 1 {
			return Ambiguous, nil
		}
		if err := rows.Scan(dest...); err != nil {
			return None, err
		}
	}
	if err := rows.Err(); err != nil {
		return None, err
	}
	if matches == 1 {
		return Found, nil
	}
	return None, nil
}

// LookupID resolves email to an account id by the package rule. The id is
// "" unless the result is Found.
func LookupID(ctx context.Context, q Querier, email string) (string, Result, error) {
	var id string
	res, err := Lookup(ctx, q, `SELECT id FROM users`, email, &id)
	if err != nil || res != Found {
		return "", res, err
	}
	return id, Found, nil
}

// Match applies the package rule to addresses already in memory (for
// example a user list fetched over the API): it returns the index of the
// address that email names, or -1 with None or Ambiguous.
func Match(stored []string, email string) (int, Result) {
	email = strings.TrimSpace(email)
	if email == "" {
		return -1, None
	}
	for i, s := range stored {
		if s == email {
			return i, Found
		}
	}
	want := Canonical(email)
	found := -1
	for i, s := range stored {
		if Canonical(s) == want {
			if found >= 0 {
				return -1, Ambiguous
			}
			found = i
		}
	}
	if found < 0 {
		return -1, None
	}
	return found, Found
}
