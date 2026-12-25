package testutil

import (
	"database/sql"
	"io"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

func TestGuestAdministratorUpgradeIsPrivate(t *testing.T) {
	first := BeforeGuestAdministratorInvariant(t)
	if _, err := first.Exec("INSERT INTO users(id,email) VALUES('private-upgrade','private@example.test')"); err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(t.Context(), first, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	check := func(db *sql.DB, wantRows, wantTriggers int) {
		t.Helper()
		var rows, triggers, foreignKeys int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM users WHERE id='private-upgrade'),
   (SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name IN ('guest_administrator_insert','guest_administrator_update')),
   (SELECT foreign_keys FROM pragma_foreign_keys)`).Scan(&rows, &triggers, &foreignKeys); err != nil {
			t.Fatal(err)
		}
		if rows != wantRows || triggers != wantTriggers || foreignKeys != 1 {
			t.Fatalf("rows=%d triggers=%d foreign_keys=%d, want %d, %d, 1", rows, triggers, foreignKeys, wantRows, wantTriggers)
		}
	}
	check(first, 1, 2)
	check(BeforeGuestAdministratorInvariant(t), 0, 0)
}
