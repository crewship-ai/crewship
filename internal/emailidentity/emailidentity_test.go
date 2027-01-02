package emailidentity

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestCanonical_FoldsASCIIOnly(t *testing.T) {
	for in, want := range map[string]string{
		"  Alice@Example.COM ": "alice@example.com",
		"bob@example.com":      "bob@example.com",
		"Émile@Exemple.fr":     "Émile@exemple.fr",
		"ÉMILE@x":              "Émile@x",
	} {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

// Go and SQLite fold the same letters, so a Canonical address compares
// equal to lower(email) exactly when SQLite says so.
func TestCanonical_AgreesWithSQLiteLower(t *testing.T) {
	db := openUsers(t)
	for _, s := range []string{"Alice@Example.COM", "ÉMILE@Exemple.FR", "ß@x", "İ@x"} {
		var lowered string
		if err := db.QueryRow(`SELECT lower(?)`, s).Scan(&lowered); err != nil {
			t.Fatal(err)
		}
		if got := Canonical(s); got != lowered {
			t.Errorf("Canonical(%q) = %q, SQLite lower = %q", s, got, lowered)
		}
	}
}

func openUsers(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, email TEXT NOT NULL UNIQUE, full_name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (id, email, full_name) VALUES
		('legacy', 'Legacy@Ex.com', 'Legacy'),
		('pair-a', 'pair@ex.com', 'A'),
		('pair-b', 'Pair@Ex.com', 'B'),
		('plain', 'plain@ex.com', 'Plain')`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestLookup_ExactThenUniqueCaseInsensitiveThenNobody(t *testing.T) {
	db := openUsers(t)
	cases := []struct {
		email string
		id    string
		res   Result
	}{
		{"plain@ex.com", "plain", Found},
		{" PLAIN@EX.COM ", "plain", Found},
		{"legacy@ex.com", "legacy", Found},
		{"Legacy@Ex.com", "legacy", Found},
		{"pair@ex.com", "pair-a", Found},
		{"Pair@Ex.com", "pair-b", Found},
		{"PAIR@EX.COM", "", Ambiguous},
		{"nobody@ex.com", "", None},
		{"", "", None},
	}
	for _, c := range cases {
		id, res, err := LookupID(t.Context(), db, c.email)
		if err != nil || id != c.id || res != c.res {
			t.Errorf("LookupID(%q) = %q, %v, %v; want %q, %v", c.email, id, res, err, c.id, c.res)
		}
	}
	var id, name string
	if res, err := Lookup(t.Context(), db, `SELECT id, full_name FROM users`, "LEGACY@ex.com", &id, &name); err != nil || res != Found || id != "legacy" || name != "Legacy" {
		t.Errorf("Lookup scanned %q %q (%v, %v)", id, name, res, err)
	}
}

func TestMatch_SameRuleInMemory(t *testing.T) {
	stored := []string{"Legacy@Ex.com", "pair@ex.com", "Pair@Ex.com"}
	for email, want := range map[string]struct {
		i   int
		res Result
	}{
		"legacy@ex.com": {0, Found},
		"Pair@Ex.com":   {2, Found},
		"PAIR@EX.COM":   {-1, Ambiguous},
		"x@ex.com":      {-1, None},
	} {
		if i, res := Match(stored, email); i != want.i || res != want.res {
			t.Errorf("Match(%q) = %d, %v; want %d, %v", email, i, res, want.i, want.res)
		}
	}
}
