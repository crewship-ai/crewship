package database

import "testing"

func TestCrewFileAccessUpgradePreservesExistingLinks(t *testing.T) {
	db := openBoundaryCopy(t, beforeNamedMigrationPath(t, "crew_file_access"), true)
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO workspaces(id,name,slug) VALUES('w','Workspace','workspace');
		INSERT INTO crews(id,workspace_id,name,slug) VALUES
			('a','w','Finance','finance'),('b','w','HR','hr'),('c','w','Sales','sales');
		INSERT INTO crew_connections(id,workspace_id,from_crew_id,to_crew_id,direction) VALUES
			('one','w','a','b','unidirectional'),('both','w','a','c','bidirectional');`)
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(t.Context(), db, newTestLogger()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"one": "unidirectional", "both": "bidirectional"} {
		var direction, forward, reverse string
		var version int
		err := db.QueryRowContext(t.Context(), `
			SELECT direction, forward_file_access, reverse_file_access, access_version
			FROM crew_connections WHERE id=?`, id).Scan(&direction, &forward, &reverse, &version)
		if err != nil {
			t.Fatal(err)
		}
		if direction != want || forward != "read_write" || reverse != "read_write" || version != 1 {
			t.Errorf("%s: direction=%s forward=%s reverse=%s version=%d", id, direction, forward, reverse, version)
		}
	}
}
