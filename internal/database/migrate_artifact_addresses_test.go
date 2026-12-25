package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// An installation that already has artifacts takes the table without touching
// them, and the table keeps the rules the short addresses rest on.
func TestArtifactAddressesMigrationOnAnInstallationWithData(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "addresses.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const addresses = 20261223010000
	if err := applyMigrationsUpTo(ctx, db.DB, addresses-1, logger); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	refused := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	one := func(want, q string) {
		t.Helper()
		var got string
		if err := db.QueryRowContext(ctx, q).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q %v, want %q", q, got, err, want)
		}
	}
	exec(`INSERT INTO users(id,email) VALUES('aa-u','a@example.test')`)
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('aa-ws','A','aa'),('aa-gone','B','bb')`)
	exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('aa-p','aa-ws','sales','Sales','aa-u','{}'),('aa-q','aa-ws','other','Other','aa-u','{}')`)

	for range 2 { // a restart applies nothing twice
		if err := Migrate(ctx, db.DB, logger); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
	}
	one("2", `SELECT count(*) FROM pages WHERE workspace_id='aa-ws'`)
	one("0", `SELECT count(*) FROM artifact_addresses`)

	const into = `INSERT INTO artifact_addresses(name,workspace_id,page_id,is_current,created_at) VALUES`
	exec(into + `('old-name','aa-ws','aa-p',0,'2026-12-23T00:00:00Z'),('new-name','aa-ws','aa-p',1,'2026-12-23T00:00:00Z'),('of-gone','aa-gone',NULL,1,'2026-12-23T00:00:00Z')`)
	refused(into + `('third-name','aa-ws','aa-p',1,'2026-12-23T00:00:00Z')`) // one current name
	refused(into + `('new-name','aa-gone',NULL,1,'2026-12-23T00:00:00Z')`)   // one name in the installation
	refused(into + `(NULL,'aa-ws','aa-q',1,'2026-12-23T00:00:00Z')`)
	for _, name := range []string{"ab", "Upper", "a b", "a/b", "a_b"} {
		refused(into + `('` + name + `','aa-ws','aa-q',1,'2026-12-23T00:00:00Z')`)
	}
	exec(`DELETE FROM pages WHERE id='aa-p'`)
	one("2", `SELECT count(*) FROM artifact_addresses WHERE workspace_id='aa-ws' AND page_id IS NULL`)
	exec(`DELETE FROM workspaces WHERE id='aa-gone'`)
	one("0", `SELECT count(*) FROM artifact_addresses WHERE name='of-gone'`)
}
