package api

import (
	"context"

	"github.com/crewship-ai/crewship/internal/emailidentity"
)

// canonicalEmail is the spelling a new account address is stored in:
// trimmed, with ASCII letters lower-cased (emailidentity.Canonical). Only
// ASCII is folded so Go agrees with SQLite's lower().
//
// users.email is unique on lower(email) through idx_users_email_nocase,
// except on an install that still holds older accounts colliding by case:
// there the index stays missing, and the server warns on every start until
// the operator resolves them (database.EnsureUsersEmailNocaseIndex). Every
// lookup goes through lookupUserByEmail / lookupUserIDByEmail, which behave the same
// with or without the index.
func canonicalEmail(s string) string {
	return emailidentity.Canonical(s)
}

// lookupUserByEmail scans the account email names into dest and reports
// whether there was one. The rule is emailidentity.Lookup: the exact stored
// address first, otherwise a case-insensitive match only when exactly one
// account has it. Two older accounts differing only in case resolve to
// neither. selectFrom ends with "FROM users"; the WHERE clause is appended.
//
// Use it wherever an address must name one account: sign-in, password
// recovery, Google sign-in, the instance owner.
func lookupUserByEmail(ctx context.Context, q emailidentity.Querier, selectFrom, email string, dest ...any) (bool, error) {
	res, err := emailidentity.Lookup(ctx, q, selectFrom, email, dest...)
	return res == emailidentity.Found, err
}

// resolveUserByEmail is lookupUserByEmail that also tells an address
// nobody holds (emailidentity.None) from one several older accounts share
// in different case (emailidentity.Ambiguous). A path that creates an
// account treats Ambiguous as taken.
func resolveUserByEmail(ctx context.Context, q emailidentity.Querier, selectFrom, email string, dest ...any) (emailidentity.Result, error) {
	return emailidentity.Lookup(ctx, q, selectFrom, email, dest...)
}

// lookupUserIDByEmail is lookupUserByEmail for the account id alone. ok is
// false when no account answers to email, and ambiguous is true when the
// address is held by several older accounts in different case, so a caller
// creating an account knows the address is nevertheless taken.
func lookupUserIDByEmail(ctx context.Context, q emailidentity.Querier, email string) (id string, ok, ambiguous bool, err error) {
	id, res, err := emailidentity.LookupID(ctx, q, email)
	return id, res == emailidentity.Found, res == emailidentity.Ambiguous, err
}
