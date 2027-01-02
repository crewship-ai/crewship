package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

func TestArtifactClientLinksMigrationOnAnInstallationWithData(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "clients.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, logger := t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := applyMigrationsUpTo(ctx, db.DB, 20261223020000-1, logger); err != nil {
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
	exec(`INSERT INTO users(id,email) VALUES('u','a@example.test'),('v','b@example.test')`)
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('w','A','aa')`)
	exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('p','w','one','One','u','{}'),('q','w','two','Two','u','{}')`)
	for range 2 { // a restart applies nothing twice
		if err := Migrate(ctx, db.DB, logger); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
	}
	one("2", `SELECT count(*) FROM pages`)
	one("0", `SELECT enabled FROM feature_flags WHERE key='artifact_client_links'`)

	const release = `INSERT INTO artifact_client_releases(page_id,workspace_id,release,version,view_json,forms_json,files_json,approved_by_user_id,approved_at,public_id,public_at) VALUES`
	one("0", `SELECT enabled FROM feature_flags WHERE key='artifact_public_links'`)
	refused(release + `('p','w',1,1,'{}','[]','[]','u','x','short','x')`)
	refused(release + `('p','w',1,1,'{}','[]','[]','u','x',printf('%026d',1),NULL)`)
	exec(release + `('p','w',1,1,'{}','[]','[]','u','x',printf('%026d',1),'x')`)
	refused(release + `('q','w',1,1,'{}','[]','[]','u','x',printf('%026d',1),'x')`)
	exec(`UPDATE pages SET name='Renamed' WHERE id='p'`)
	one("1", `SELECT count(*) FROM artifact_client_releases WHERE public_id IS NOT NULL`)
	// Another owner, and the one before again: the address is gone for good.
	exec(`UPDATE pages SET owner_user_id='v' WHERE id='p'`)
	exec(`UPDATE pages SET owner_user_id='u' WHERE id='p'`)
	one("0", `SELECT count(*) FROM artifact_client_releases WHERE public_id IS NOT NULL OR public_at IS NOT NULL`)
	one("1", `SELECT count(*) FROM audit_logs WHERE action='artifact.public_link_off' AND entity_id='p'`)
	exec(`DELETE FROM artifact_client_releases`)

	const person = `INSERT INTO artifact_client_recipients(id,workspace_id,page_id,name,email,ttl_days,expires_at,issued_by_user_id,created_at,link_issued_at) VALUES`
	exec(person + `('r','w','p','Jana','jana@example.test',30,'2027-01-01T00:00:00Z','v','2026-12-23T00:00:00Z','2026-12-23T00:00:00Z')`)
	exec(person + `('s','w','q','Jana','jana@example.test',30,'2027-01-01T00:00:00Z','v','2026-12-23T00:00:00Z','2026-12-23T00:00:00Z')`)
	refused(person + `('t','w','p','Other','jana@example.test',30,'x','v','x','x')`)
	refused(person + `('t','w','p','Upper','Upper@example.test',30,'x','v','x','x')`)
	refused(person + `('t','w','p','Forever','t@example.test',366,'x','v','x','x')`)

	const answers = `INSERT INTO artifact_client_answers(id,workspace_id,page_id,recipient_id,member_user_id,form_id,revision) VALUES`
	exec(answers + `('a','w','p','r',NULL,'f',1),('b','w','p',NULL,'v','f',1)`)
	refused(answers + `('c','w','p','r',NULL,'f',1)`)
	refused(answers + `('c','w','p',NULL,NULL,'f',1)`)
	refused(answers + `('c','w','p','s','v','f',1)`)

	const message = `INSERT INTO artifact_client_messages(id,workspace_id,page_id,recipient_id,author_kind,author_user_id,body,created_at) VALUES`
	exec(message + `('m','w','p','r','client',NULL,'Hello','x'),('n','w','p','r','member','v','Hi','x')`)
	refused(message + `('o','w','p','r','client','v','I am the client','x')`)
	exec(`INSERT INTO artifact_client_sessions(token_hash,recipient_id,created_at,expires_at) VALUES('h','r','x','x')`)

	const drawing = `INSERT INTO artifact_client_release_drawings(page_id,workspace_id,release,path,sha256,pages,missing_json,unchecked,content) VALUES`
	one("0", `SELECT coalesce((SELECT used_bytes FROM artifact_storage_workspaces WHERE workspace_id='w'),0)`)
	exec(drawing + `('p','w',1,'a.dxf',printf('%064d',1),1,'{}',0,x'255044')`)
	refused(drawing + `('p','w',2,'a.dxf',printf('%064d',1),1,'{}',0,x'255044')`)
	refused(drawing + `('p','w',1,'b.dxf',printf('%064d',1),1,'{}',0,zeroblob(8388609))`)
	one("136", `SELECT used_bytes FROM artifact_storage_workspaces WHERE workspace_id='w'`)

	// Who issued the link leaves; what the client wrote stays.
	exec(`DELETE FROM users WHERE id='v'`)
	one("1", `SELECT count(*) FROM artifact_client_recipients WHERE id='r' AND issued_by_user_id IS NULL`)
	one("a", `SELECT group_concat(id) FROM artifact_client_answers`)
	one("2", `SELECT count(*) FROM artifact_client_messages WHERE author_user_id IS NULL`)
	exec(`DELETE FROM pages WHERE id='p'`)
	one("0", `SELECT (SELECT count(*) FROM artifact_client_sessions)+(SELECT count(*) FROM artifact_client_answers)+(SELECT count(*) FROM artifact_client_messages)`)
	one("s", `SELECT group_concat(id) FROM artifact_client_recipients`)
	one("0", `SELECT (SELECT count(*) FROM artifact_client_release_drawings)+(SELECT used_bytes FROM artifact_storage_workspaces WHERE workspace_id='w')`)
}
