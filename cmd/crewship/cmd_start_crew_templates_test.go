package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// A fresh installation must carry the builtin crew templates without anyone
// having listed them first; the dataset seed hires from api-integrations
// by slug and got 404 on an untouched catalog.
func TestSeedBuiltinCrewTemplatesAtStart(t *testing.T) {
	db := testutil.MigratedDB(t)
	count := func() int {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM crew_templates WHERE is_builtin = 1 AND workspace_id IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := db.Exec(`DELETE FROM crew_templates`); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	seedBuiltinCrewTemplatesAtStart(context.Background(), db.DB, logger)
	first := count()
	if first == 0 {
		t.Fatal("no builtin crew templates after start")
	}
	var slug string
	if err := db.QueryRow(`SELECT slug FROM crew_templates WHERE slug = 'api-integrations' AND is_builtin = 1`).Scan(&slug); err != nil {
		t.Fatalf("api-integrations template missing: %v", err)
	}
	seedBuiltinCrewTemplatesAtStart(context.Background(), db.DB, logger)
	if again := count(); again != first {
		t.Fatalf("second start changed the catalog: %d -> %d", first, again)
	}
}
