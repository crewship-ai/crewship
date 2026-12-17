package database

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// An address is one account whatever its letter case: after the migration
// the database refuses a second spelling of a taken address.
func TestUsersEmailNocase_RefusesACaseVariantOfATakenAddress(t *testing.T) {
	db := migrationBoundaryDB(t)
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	if err := MigrateSkipping(t.Context(), db, logger, "users_email_nocase"); err != nil {
		t.Fatal(err)
	}
	// Spellings stored before the migration are kept as they are.
	if _, err := db.Exec(`INSERT INTO users(id,email) VALUES('a','Alice@Example.com'),('b','bob@example.com')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.QueryRow(`SELECT email FROM users WHERE id='a'`).Scan(&stored); err != nil || stored != "Alice@Example.com" {
		t.Fatalf("existing address rewritten: %q %v", stored, err)
	}
	for _, variant := range []string{"alice@example.com", "ALICE@EXAMPLE.COM", "Bob@Example.com"} {
		_, err := db.Exec(`INSERT INTO users(id,email) VALUES(?,?)`, "x-"+variant, variant)
		if err == nil {
			t.Fatalf("a second account for %q was accepted", variant)
		}
		if !strings.Contains(err.Error(), usersEmailNocaseIndex) {
			t.Fatalf("insert %q failed for another reason: %v", variant, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO users(id,email) VALUES('c','carol@example.com')`); err != nil {
		t.Fatalf("a new address is refused: %v", err)
	}
}

// An install whose accounts already collide by case keeps booting: the
// migration names the colliding accounts by id and leaves the index off,
// rather than choosing whose account wins.
func TestUsersEmailNocase_ReportsExistingCollisionsWithoutFailingTheBoot(t *testing.T) {
	db := migrationBoundaryDB(t)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	if err := MigrateSkipping(t.Context(), db, logger, "users_email_nocase"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id,email) VALUES('owner','owner@example.com'),('twin','Owner@Example.com'),('solo','solo@example.com')`); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	if err := Migrate(t.Context(), db, logger); err != nil {
		t.Fatalf("a collision must not fail the boot: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, usersEmailNocaseIndex).Scan(&n); err != nil || n != 0 {
		t.Fatalf("index created over colliding rows: n=%d err=%v", n, err)
	}
	out := logs.String()
	if !strings.Contains(out, "owner,twin") && !strings.Contains(out, "twin,owner") {
		t.Fatalf("collision not reported by account id: %s", out)
	}
	if strings.Contains(strings.ToLower(out), "owner@example.com") {
		t.Fatalf("the report names an address: %s", out)
	}
	if !strings.Contains(out, usersEmailNocaseIndexSQL) {
		t.Fatalf("the report does not give the remedy: %s", out)
	}
}
