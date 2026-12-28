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
	db := openBoundaryCopy(t, beforeNamedMigrationPath(t, "users_email_nocase"), false)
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
	db := openBoundaryCopy(t, beforeNamedMigrationPath(t, "users_email_nocase"), false)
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
	if !strings.Contains(out, "next start") {
		t.Fatalf("the report does not say how the index comes back: %s", out)
	}
}

// The index skipped at upgrade is not forgotten: every start warns while
// the collision remains, and the first start after the operator resolves it
// creates the index.
func TestUsersEmailNocase_IndexIsRecheckedOnEveryStart(t *testing.T) {
	db := openBoundaryCopy(t, beforeNamedMigrationPath(t, "users_email_nocase"), false)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	if err := MigrateSkipping(t.Context(), db, logger, "users_email_nocase"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id,email) VALUES('owner','owner@example.com'),('twin','Owner@Example.com')`); err != nil {
		t.Fatal(err)
	}
	indexed := func() bool {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, usersEmailNocaseIndex).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	for boot := 1; boot <= 2; boot++ {
		logs.Reset()
		if err := Migrate(t.Context(), db, logger); err != nil {
			t.Fatalf("boot %d: %v", boot, err)
		}
		if indexed() {
			t.Fatalf("boot %d: index created over colliding rows", boot)
		}
		if !strings.Contains(logs.String(), "owner,twin") && !strings.Contains(logs.String(), "twin,owner") {
			t.Fatalf("boot %d: the collision was not reported again: %s", boot, logs.String())
		}
	}
	if _, err := db.Exec(`UPDATE users SET email='twin@example.com' WHERE id='twin'`); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	if err := Migrate(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	if !indexed() {
		t.Fatal("the index was not created once the collision was resolved")
	}
	if strings.Contains(logs.String(), "letter case") {
		t.Fatalf("a resolved install is still warned: %s", logs.String())
	}
	if ok, err := EnsureUsersEmailNocaseIndex(t.Context(), db, logger); err != nil || !ok {
		t.Fatalf("ensure on an indexed install = %v, %v", ok, err)
	}
}
