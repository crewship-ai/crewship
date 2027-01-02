package database

import (
	"database/sql"
	"log/slog"
	"testing"
)

// Links made before the directions had their own file access keep what they
// granted, through this step and every later one.
func TestCrewFileAccessMigrationKeepsExistingLinks(t *testing.T) {
	t.Parallel()
	db := openBeforeMigration(t, 20260927074800).DB
	old := crewConnectionsSchema(t, db)
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO workspaces(id,name,slug) VALUES('w','Workspace','workspace');
		INSERT INTO crews(id,workspace_id,name,slug) VALUES
			('a','w','Finance','finance'),('b','w','HR','hr'),('c','w','Sales','sales');
		INSERT INTO crew_connections(id,workspace_id,from_crew_id,to_crew_id,direction) VALUES
			('one','w','a','b','unidirectional'),('both','w','a','c','bidirectional');`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(t.Context(), db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"one": "unidirectional", "both": "bidirectional"} {
		var direction, forward, reverse string
		var version int
		if err := db.QueryRowContext(t.Context(), `
			SELECT direction, forward_file_access, reverse_file_access, access_version
			FROM crew_connections WHERE id=?`, id).Scan(&direction, &forward, &reverse, &version); err != nil {
			t.Fatal(err)
		}
		if direction != want || forward != "read_write" || reverse != "read_write" || version != 1 {
			t.Errorf("%s: direction=%s forward=%s reverse=%s version=%d", id, direction, forward, reverse, version)
		}
	}

	// internal/api checks what the converted links allow. It starts from the
	// current schema with this step taken back, which must be the old table.
	if _, err := db.ExecContext(t.Context(), `
		ALTER TABLE crew_connections DROP COLUMN forward_file_access;
		ALTER TABLE crew_connections DROP COLUMN reverse_file_access;
		ALTER TABLE crew_connections DROP COLUMN access_version`); err != nil {
		t.Fatal(err)
	}
	if got := crewConnectionsSchema(t, db); got != old {
		t.Errorf("crew_connections taken back:\n%s\nbefore the migration:\n%s", got, old)
	}
}

// crewConnectionsSchema is the table with its indexes and triggers.
func crewConnectionsSchema(t *testing.T, db *sql.DB) string {
	t.Helper()
	var schema sql.NullString
	if err := db.QueryRowContext(t.Context(), `
		SELECT group_concat(sql, char(10)) FROM (
			SELECT sql FROM sqlite_master WHERE tbl_name='crew_connections' AND sql IS NOT NULL ORDER BY type, name)`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	if schema.String == "" {
		t.Fatal("no crew_connections table")
	}
	return schema.String
}
