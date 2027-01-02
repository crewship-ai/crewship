//go:build !race

package testutil

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil/migratedtemplate"
)

// A race binary gets its old databases from the helper. Here, where the
// migrations are cheap, they are compared with those of the test process.
func TestNormalHelperBuildsTheSameOldDatabases(t *testing.T) {
	plan, reason, err := normalTemplatePlan()
	if err != nil || reason != "" {
		t.Fatalf("the checkout and its SDK must run the helper: %q %v", reason, err)
	}
	root := t.TempDir()
	for name, variant := range map[string]migratedtemplate.Variant{
		"before rc.5's first change": {Before: "chat_start_queued_item"},
		"before Composio":            {Before: "composio_own_keys"},
		"before private chats":       {Before: "private_artifact_conversation_context", Memory: true},
		"without the invariant":      {Without: "guest_administrator_invariant", Memory: true},
	} {
		t.Run(name, func(t *testing.T) {
			open := func(build func(string) error) *sql.DB {
				t.Helper()
				path := filepath.Join(t.TempDir(), "old.db")
				if err := build(path); err != nil {
					t.Fatal(err)
				}
				db, err := sql.Open("sqlite", "file:"+path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				return db
			}
			plan := plan
			plan.variant = variant
			helper := open(func(path string) error { return plan.buildFixture(t.Context(), root, path) })
			here := open(func(path string) error { return migratedtemplate.BuildVariant(context.Background(), path, variant) })
			if !reflect.DeepEqual(objectNames(t, helper), objectNames(t, here)) {
				t.Error("the schemas differ")
			}
			left, right := snapshotFixtureRows(t, helper), snapshotFixtureRows(t, here)
			if len(left["_migrations"]) == 0 || len(left) != len(right) {
				t.Errorf("tables: %d and %d, migrations: %d", len(left), len(right), len(left["_migrations"]))
			}
			for table, rows := range left {
				if !reflect.DeepEqual(rows, right[table]) {
					t.Errorf("rows of %s differ: %d and %d", table, len(rows), len(right[table]))
				}
			}
			var named int
			if err := helper.QueryRow(`SELECT count(*) FROM _migrations WHERE name IN (?, ?)`, variant.Before, variant.Without).Scan(&named); err != nil || named != 0 {
				t.Errorf("the named migration ran: %d, %v", named, err)
			}
		})
	}
}

func TestNormalHelperReceiptNamesTheOldDatabase(t *testing.T) {
	plan, _ := helperControlPlan(t, t.TempDir())
	plan.variant = migratedtemplate.Variant{Before: "composio_own_keys"}
	// The control helper answers as one that built the current schema.
	if err := plan.buildFixture(t.Context(), t.TempDir(), filepath.Join(t.TempDir(), "old.db")); err == nil {
		t.Fatal("a database of another version was accepted")
	}
}
