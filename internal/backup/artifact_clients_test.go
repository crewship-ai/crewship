package backup_test

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
)

func seedClient(t *testing.T, db *sql.DB, ws string) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('garden','` + ws + `','garden','Garden','u_admin','{}')`,
		`INSERT INTO artifact_client_releases(page_id,workspace_id,release,version,view_json,forms_json,files_json,approved_by_user_id,approved_at,public_id,public_at) VALUES('garden','` + ws + `',3,2,'{}','["wishes"]','[]','u_admin','2026-12-22T00:00:00Z','HASH-OF-PUBLIC-ADDRESS-26','2026-12-22T00:00:00Z')`,
		`INSERT INTO artifact_client_release_drawings(page_id,workspace_id,release,path,sha256,pages,missing_json,unchecked,content) VALUES('garden','` + ws + `',3,'plan.dxf','` + strings.Repeat("d", 64) + `',1,'{"image":1}',2,x'255044460080ff')`,
		`INSERT INTO artifact_client_recipients(id,workspace_id,page_id,name,email,token_hash,next_token_hash,next_expires_at,code_hash,ttl_days,expires_at,issued_by_user_id,created_at,link_issued_at) VALUES('jana','` + ws + `','garden','Jana','jana@example.com','HASH-OF-LINK','HASH-OF-NEXT','2027-01-01T00:00:00Z','HASH-OF-CODE',30,'2027-01-22T00:00:00Z','u_admin','2026-12-22T00:00:00Z','2026-12-22T00:00:00Z')`,
		`INSERT INTO artifact_client_sessions(token_hash,recipient_id,created_at,expires_at) VALUES('HASH-OF-SESSION','jana','2026-12-22T00:00:00Z','2027-01-22T00:00:00Z')`,
		`INSERT INTO artifact_client_answers(id,workspace_id,page_id,recipient_id,form_id,revision,draft_json,sent_json,sent_questions,sent_version,sent_at) VALUES('answer','` + ws + `','garden','jana','wishes',2,'{"style":"new"}','{"style":"old"}','[]',2,'2026-12-22T00:00:00Z')`,
		`INSERT INTO artifact_client_messages(id,workspace_id,page_id,recipient_id,author_kind,body,created_at) VALUES('message','` + ws + `','garden','jana','client','Hello','2026-12-22T00:00:00Z')`,
		`INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title) VALUES('notice','` + ws + `','message','client-answers:jana:u_admin','u_admin','Jana sent answers in Garden')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClientLinksComeBackRevoked(t *testing.T) {
	source := openDurableArtifactBackupDB(t)
	ws := seedWorkspace(t, source)
	seedClient(t, source, ws)
	dump, err := backup.DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := backup.MarshalDump(dump)
	if err != nil || !bytes.Contains(raw, []byte("jana@example.com")) || bytes.Contains(raw, []byte("HASH-OF")) {
		t.Fatalf("the backup keeps a link, a code or a sign-in (%v)", err)
	}
	bundle, err := backup.CreateBackup(t.Context(), source, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Passphrase: artifactAddressesPass, Actor: artifactFilesActor})
	if err != nil {
		t.Fatal(err)
	}
	for name, as := range map[string]string{"restored": "", "a copy": "garden-copy"} {
		t.Run(name, func(t *testing.T) {
			target := openDurableArtifactBackupDB(t)
			if _, err := backup.RestoreConfirmed(t.Context(), target, backup.RestoreOptions{Path: bundle.Path, Passphrase: artifactAddressesPass, Actor: artifactFilesActor, AsWorkspace: as}); err != nil {
				t.Fatal(err)
			}
			for what, query := range map[string]string{
				"revoked client without credentials": `SELECT count(*) FROM artifact_client_recipients WHERE email='jana@example.com' AND revoked_at IS NOT NULL AND token_hash IS NULL AND next_token_hash IS NULL AND code_hash IS NULL`,
				"answers and draft":                  `SELECT count(*) FROM artifact_client_answers a JOIN artifact_client_recipients c ON c.id=a.recipient_id AND c.page_id=a.page_id WHERE draft_json='{"style":"new"}' AND sent_json='{"style":"old"}'`,
				"message":                            `SELECT count(*) FROM artifact_client_messages m JOIN artifact_client_recipients c ON c.id=m.recipient_id`,
				"release":                            `SELECT count(*) FROM artifact_client_releases r JOIN pages p ON p.id=r.page_id WHERE release=3 AND r.public_id IS NULL AND r.public_at IS NULL`,
				"drawing of the release":             `SELECT count(*) FROM artifact_client_release_drawings d JOIN artifact_client_releases r ON r.page_id=d.page_id AND r.workspace_id=d.workspace_id AND r.release=d.release WHERE d.path='plan.dxf' AND d.unchecked=2 AND typeof(d.content)='blob' AND d.content=x'255044460080ff'`,
				"no sign-in":                         `SELECT count(*)=0 FROM artifact_client_sessions`,
			} {
				var n int
				if err := target.QueryRow(query).Scan(&n); err != nil || n != 1 {
					t.Errorf("%s: %d %v", what, n, err)
				}
			}
		})
	}
}

// A copy of the whole server is older than a revocation can be.
func TestClientLinksDoNotComeBackWithTheWholeServer(t *testing.T) {
	f := newInstanceFixture(t)
	seedClient(t, f.db, "ws_e2e_1")
	created := f.create(t, true)
	dataDir := filepath.Join(t.TempDir(), "recovered")
	report, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: dataDir, Actor: "u_admin"})
	if err != nil || report.Result != backup.RestoreResultOK {
		t.Fatalf("recovery %#v: %v", report, err)
	}
	recovered, err := database.Open("file:" + filepath.Join(dataDir, "crewship.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	for what, query := range map[string]string{
		"revoked client without credentials": `SELECT count(*) FROM artifact_client_recipients WHERE id='jana' AND revoked_at IS NOT NULL AND token_hash IS NULL AND next_token_hash IS NULL AND next_expires_at IS NULL AND code_hash IS NULL`,
		"release without its public link":    `SELECT count(*) FROM artifact_client_releases WHERE release=3 AND public_id IS NULL AND public_at IS NULL`,
		"answers":                            `SELECT count(*) FROM artifact_client_answers WHERE recipient_id='jana'`,
		"no sign-in":                         `SELECT count(*)=0 FROM artifact_client_sessions`,
	} {
		var n int
		if err := recovered.QueryRow(query).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s: %d %v", what, n, err)
		}
	}
}

// Erasing a client holds against a backup made before it, also when the same
// person was invited again since.
func TestErasedClientStaysErasedAfterARestore(t *testing.T) {
	db := openDurableArtifactBackupDB(t)
	ws := seedWorkspace(t, db)
	seedClient(t, db, ws)
	bundle, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Passphrase: artifactAddressesPass, Actor: artifactFilesActor})
	if err != nil {
		t.Fatal(err)
	}
	const again = `INSERT INTO artifact_client_recipients(id,workspace_id,page_id,name,email,ttl_days,expires_at,issued_by_user_id,created_at,link_issued_at) SELECT 'again',workspace_id,id,'Jana','jana@example.com',30,'2027-01-22T00:00:00Z','u_admin','2026-12-22T00:00:00Z','2026-12-22T00:00:00Z' FROM pages WHERE id='garden'`
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM artifact_client_recipients WHERE id='jana'`)
	exec(`DELETE FROM inbox_items WHERE id='notice'`)
	exec(`INSERT INTO artifact_client_erasures(recipient_id,erased_at) VALUES('jana','2026-12-22T00:00:00Z')`)
	exec(again)
	gone := func(when string) {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM artifact_client_recipients WHERE id<>'again')+(SELECT count(*) FROM artifact_client_answers WHERE recipient_id IS NOT NULL)+(SELECT count(*) FROM artifact_client_messages)+(SELECT count(*) FROM inbox_items WHERE source_id LIKE 'client-%')`).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: %d rows about the erased client %v", when, n, err)
		}
	}
	restore := func(when string, options backup.RestoreOptions) {
		t.Helper()
		options.Path, options.Passphrase, options.Actor = bundle.Path, artifactAddressesPass, artifactFilesActor
		if _, err := backup.RestoreConfirmed(t.Context(), db, options); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		gone(when)
	}
	const lost = `DELETE FROM artifact_client_releases`
	exec(lost) // something the restore brings back
	restore("into the same place", backup.RestoreOptions{})
	restore("as a copy", backup.RestoreOptions{AsWorkspace: "garden-copy"})
	// Without the list, as after an older version, the answers of a client who
	// did not land do not stop the restore.
	exec(`DELETE FROM artifact_client_erasures`)
	exec(lost + ` WHERE page_id='garden'`)
	if _, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: bundle.Path, Passphrase: artifactAddressesPass, Actor: artifactFilesActor}); err != nil {
		t.Fatalf("answers without their client: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM artifact_client_answers a LEFT JOIN artifact_client_recipients c ON c.id=a.recipient_id WHERE a.recipient_id IS NOT NULL AND c.id IS NULL`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d answers without a client: %v", n, err)
	}
	exec(`INSERT INTO artifact_client_erasures(recipient_id,erased_at) VALUES('jana','2026-12-22T00:00:00Z')`)
	exec(`DELETE FROM inbox_items WHERE id='notice'`)
	restore("in place of the workspace", backup.RestoreOptions{Replace: true})
	if err := db.QueryRow(`SELECT count(*) FROM artifact_client_erasures`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the list after a replacement: %d %v", n, err)
	}
}
