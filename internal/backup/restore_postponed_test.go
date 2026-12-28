package backup_test

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

func rowCounts(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()
	return countTableRows(t, db, rightsList(t, db, `SELECT name FROM sqlite_schema WHERE type='table' AND sql NOT LIKE 'CREATE VIRTUAL%'`))
}

// The test owns its database and nothing writes while it takes a snapshot.
// Ask SQLite about every table in batches instead of preparing a separate
// statement for each of the hundreds of mostly empty tables.
func countTableRows(t *testing.T, db *sql.DB, tables []string) map[string]int {
	t.Helper()
	out := make(map[string]int, len(tables))
	for batch := range slices.Chunk(tables, 100) {
		queries := make([]string, len(batch))
		counts := make([]int, len(batch))
		targets := make([]any, len(batch))
		for i, table := range batch {
			queries[i] = `(SELECT count(*) FROM "` + strings.ReplaceAll(table, `"`, `""`) + `")`
			targets[i] = &counts[i]
		}
		if err := db.QueryRow("SELECT " + strings.Join(queries, ",")).Scan(targets...); err != nil {
			t.Fatal(err)
		}
		for i, table := range batch {
			out[table] = counts[i]
		}
	}
	return out
}

// A backup goes only into the workspace it was made of. Anything else is
// refused before a change, a dry run like the restore itself.
func TestRestoreRefusesEveryOtherTarget(t *testing.T) {
	source := openMigratedDB(t)
	bundle := seedRights(t, source).Path
	existing := backup.NewRestoreFixture(t, source, bundle)
	empty := backup.NewRestoreFixture(t, openMigratedDB(t), bundle)
	for name, c := range map[string]struct {
		opts    backup.RestoreOptions
		prepare []string
		empty   bool
		says    string
	}{
		"replace":           {opts: backup.RestoreOptions{Replace: true}, says: "cannot be replaced"},
		"new workspace":     {opts: backup.RestoreOptions{AsWorkspace: "copy"}, says: "new workspace"},
		"new crew":          {opts: backup.RestoreOptions{AsCrew: "copy"}, says: "new workspace"},
		"deleted workspace": {prepare: []string{`UPDATE workspaces SET deleted_at='2026-02-01T00:00:00Z' WHERE id='ws_e2e_1'`}, says: "was deleted"},
		"another server":    {empty: true, says: "not on this server"},
		"same name only":    {empty: true, prepare: []string{`INSERT INTO workspaces(id,name,slug) VALUES('other','Other','e2e-ws')`}, says: "not on this server"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := existing
			if c.empty {
				fixture = empty
			}
			db, path, release := fixture.Copy(t)
			defer release()
			rightsExec(t, db, c.prepare...)
			before := rowCounts(t, db)
			for _, dry := range []bool{true, false} {
				docker := &recordingOps{}
				opts := c.opts
				opts.Path, opts.DryRun, opts.InstanceAdmin = path, dry, true
				opts.Actor, opts.Passphrase = memberRemovalActor, memberRemovalPassphrase
				opts.DockerOps, opts.ContainerFor = docker, func(id, slug string) string { return slug + id }
				_, err := backup.RestoreBackup(context.Background(), db, opts)
				if !errors.Is(err, backup.ErrRestorePostponed) {
					t.Fatalf("dry run %t: %v", dry, err)
				}
				for _, want := range []string{c.says, "crewship recover", "Nothing was changed"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%q does not say %q", err, want)
					}
				}
				if len(docker.written) != 0 {
					t.Errorf("files were written: %q", docker.written)
				}
				if now := rowCounts(t, db); !maps.Equal(before, now) {
					t.Errorf("rows changed")
				}
			}
		})
	}
}

// Rows that are here are no loss. The restore says how many there are, and
// one that has nothing to add is no failure.
func TestRowsThatAreHereAreNoLoss(t *testing.T) {
	db := openMigratedDB(t)
	created := seedRights(t, db)
	rightsExec(t, db,
		`DELETE FROM page_grants WHERE page_id='lost'`, `DELETE FROM pages WHERE id='lost'`,
		`UPDATE pages SET name='Renamed today' WHERE id='page'`)
	for round := range 2 {
		result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path})
		if got := rightsList(t, db, `SELECT id||' '||name FROM pages ORDER BY id`); len(got) != 2 || got[0] != "lost Lost" || got[1] != "page Renamed today" {
			t.Fatalf("pages are %q", got)
		}
		if want := 1 + round; result.ArtifactsKept != want {
			t.Errorf("round %d: %d artifacts kept, want %d", round, result.ArtifactsKept, want)
		}
		if len(result.RowsInsertedShortfalls) != 0 {
			t.Errorf("round %d: rows that are here read as a loss: %+v", round, result.RowsInsertedShortfalls)
		}
	}
}
