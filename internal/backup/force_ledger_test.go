package backup

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the validator directly: the current writer refuses unreadable
// ledgers before publishing. The prefix case mimics an older writer that
// counted both rows but stopped recording versions at the first scan error.
func TestForceLedgerValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		second   any
		versions []int
		want     string
	}{
		{"matching prefix hides unreadable tail", "broken", []int{1}, "scan _migrations row"},
		{"different known version", 2, []int{1, 3}, "differs from the manifest"},
		{"matching versions", 2, []int{1, 2}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "crewship.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE _migrations(version INTEGER UNIQUE)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO _migrations VALUES(1),(?)", tc.second); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			ex := extractedInstance{index: &InstanceIndex{}, dbBytes: int64(len(data)), dbSHA: fmt.Sprintf("%x", sha256.Sum256(data))}
			m := &Manifest{SchemaMigrationVersions: tc.versions, Contents: Contents{
				Instance:       &InstanceContents{DatabaseBytes: ex.dbBytes, DatabaseSHA256: ex.dbSHA},
				TableRowCounts: map[string]int{"_migrations": 2},
			}}
			err = ex.validateForceContents(t.Context(), m, dir)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validation error = %v, want %q", err, tc.want)
			}
		})
	}
}
