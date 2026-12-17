package main

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// The host-side admin commands find an account by email with the server's
// rule: exact spelling first, then the one case-insensitive match, and an
// address two older accounts share is refused rather than guessed.
func TestLookupLocalUser_FollowsTheSharedAddressRule(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, email TEXT UNIQUE, full_name TEXT);
		INSERT INTO users VALUES ('legacy','Legacy@Ex.com','Legacy'),('a','pair@ex.com','A'),('b','Pair@Ex.com','B')`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for email, want := range map[string]string{"legacy@ex.com": "legacy", "Pair@Ex.com": "b", "pair@ex.com": "a"} {
		var id, name string
		if err := lookupLocalUser(ctx, db, "SELECT id, COALESCE(full_name, '') FROM users", email, &id, &name); err != nil || id != want {
			t.Errorf("lookup %q = %q (err %v), want %q", email, id, err, want)
		}
	}
	var id string
	if err := lookupLocalUser(ctx, db, "SELECT id FROM users", "PAIR@EX.COM", &id); err == nil || !strings.Contains(err.Error(), "more than one account") {
		t.Errorf("ambiguous lookup err = %v", err)
	}
	if err := lookupLocalUser(ctx, db, "SELECT id FROM users", "nobody@ex.com", &id); err == nil || !strings.Contains(err.Error(), "no user") {
		t.Errorf("missing lookup err = %v", err)
	}
}

// crewship admin user (sessions, revoke-session, sign-out, unlock) picks the
// account from the server's list by the same rule.
func TestPickAdminUser_FollowsTheSharedAddressRule(t *testing.T) {
	users := []adminAPIUser{
		{ID: "legacy", Email: "Legacy@Ex.com"},
		{ID: "a", Email: "pair@ex.com"},
		{ID: "b", Email: "Pair@Ex.com"},
	}
	for email, want := range map[string]string{"legacy@ex.com": "legacy", " Pair@Ex.com ": "b", "pair@ex.com": "a"} {
		if id, err := pickAdminUser(users, email); err != nil || id != want {
			t.Errorf("pick %q = %q (err %v), want %q", email, id, err, want)
		}
	}
	if _, err := pickAdminUser(users, "PAIR@EX.COM"); err == nil || !strings.Contains(err.Error(), "more than one account") {
		t.Errorf("ambiguous pick err = %v", err)
	}
	if _, err := pickAdminUser(users, "nobody@ex.com"); err == nil || !strings.Contains(err.Error(), "no account") {
		t.Errorf("missing pick err = %v", err)
	}
}
