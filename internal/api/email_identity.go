package api

import "strings"

// canonicalEmail is the one spelling an account address is stored and
// compared in: trimmed and lower-cased. Two addresses that differ only in
// letter case name the same mailbox in practice and must name the same
// account — users.email is unique on lower(email) (migration
// users_email_nocase), and every lookup of an account by address compares
// lower(email) with this form. Before this, accounts were unique only by
// exact text, so "Alice@x" and "alice@x" could be two people, and anything
// that matched an address without regard to case (the instance owner,
// invitations) could pick the wrong one.
func canonicalEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
