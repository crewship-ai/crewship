package skills

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// An import that nobody gave a check replaces nothing, and one that met another
// writer starts over with the whole transaction, its check included.
func TestReplacingASkillAlwaysAsks(t *testing.T) {
	db := newCovTestDB(t)
	if _, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws1','W','w') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	text := func(s string) ImportRequest {
		return ImportRequest{Content: "---\nname: taught\ndescription: A skill used by this test\nlicense: MIT\n---\n\n" + s + "\n"}
	}
	stored := func() string {
		var s string
		if err := db.QueryRow(`SELECT content FROM skills WHERE slug='taught'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(s)
	}
	imp := NewImporter(db, covTestLogger())
	if _, err := imp.Import(t.Context(), "ws1", "u", text("first")); err != nil {
		t.Fatal(err)
	}
	if _, err := imp.Import(t.Context(), "ws1", "u", text("second")); !errors.Is(err, errRewriteUnchecked) || stored() != "first" {
		t.Errorf("without a check: %v, stored %q", err, stored())
	}
	for _, c := range []struct {
		busy, asked int
		want        string
	}{{2, 3, "second"}, {9, rewriteAttempts, "first"}} {
		if _, err := db.Exec(`UPDATE skills SET content='first' WHERE slug='taught'`); err != nil {
			t.Fatal(err)
		}
		asked := 0
		imp.MayRewrite = func(context.Context, *sql.Tx, string) error {
			if asked++; asked <= c.busy {
				return errors.New("database is locked (5) (SQLITE_BUSY)")
			}
			return nil
		}
		_, err := imp.Import(t.Context(), "ws1", "u", text("second"))
		if (err == nil) != (c.want == "second") || asked != c.asked || stored() != c.want {
			t.Errorf("busy %d times: %v, asked %d, stored %q", c.busy, err, asked, stored())
		}
	}
	refused, asked := errors.New("no"), 0
	imp.MayRewrite = func(context.Context, *sql.Tx, string) error { asked++; return refused }
	if _, err := imp.Import(t.Context(), "ws1", "u", text("third")); !errors.Is(err, refused) || asked != 1 {
		t.Errorf("refused: %v, asked %d", err, asked)
	}
}
