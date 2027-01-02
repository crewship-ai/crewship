package backup_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/backup"
)

const artifactFilesMigration = 20261222020000

// artifactFilesBundle publishes a project with one attached file and backs its
// workspace up. write=false leaves the file off the disk.
func artifactFilesBundle(t *testing.T, write bool, contents []string) (path, ws, sha string, content []byte, m *backup.Manifest) {
	t.Helper()
	source := openDurableArtifactBackupDB(t)
	ws = seedWorkspace(t, source)
	if _, err := source.Exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('gallery',?,'gallery','Gallery','u_admin','{}')`, ws); err != nil {
		t.Fatal(err)
	}
	store := artifacts.NewVersionStore(source, artifacts.VersionOptions{Enabled: true})
	key := artifacts.VersionKey{WorkspaceID: ws, PageID: "gallery"}
	auth := func(context.Context, *sql.Tx) (string, error) { return "u_admin", nil }
	if _, err := store.Apply(t.Context(), key, artifacts.VersionRequest{EntryPoint: "index.html", Files: map[string]artifacts.VersionFile{"index.html": {Content: []byte("<h1>Gallery"), MediaType: "text/html"}}}, auth); err != nil {
		t.Fatal(err)
	}
	content = []byte{0xff, 0xd8, 0, 0xff, 128, 7}
	sum := sha256.Sum256(content)
	sha = hex.EncodeToString(sum[:])
	root := t.TempDir()
	if write {
		p := filepath.Join(root, "attachments", ws, sha[:2], sha)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.ApplyFiles(t.Context(), key, artifacts.FilesRequest{BaseVersion: 1, Add: []artifacts.AttachedFile{{Path: "photos/a.jpg", SHA256: sha, Size: int64(len(content)), MediaType: "image/jpeg", SourceCrewID: "c_alpha", SourcePath: "shared/a.jpg", SourceUserID: "u_admin"}}}, auth); err != nil {
		t.Fatal(err)
	}
	created, err := backup.CreateBackup(t.Context(), source, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Passphrase: "artifact-files-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: root, Categories: contents})
	if err != nil {
		t.Fatal(err)
	}
	return created.Path, ws, sha, content, created.Manifest
}

var artifactFilesActor = backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}

func TestArtifactFilesRideWorkspaceBundles(t *testing.T) {
	for name, c := range map[string]struct {
		contents []string
		fork     bool
	}{
		"everything":         {},
		"fork":               {fork: true},
		"pages without att.": {contents: []string{backup.CategoryPages}},
	} {
		t.Run(name, func(t *testing.T) {
			path, ws, sha, content, m := artifactFilesBundle(t, true, c.contents)
			if m.Contents.AttachmentsIncluded != 1 || m.Contents.AttachmentsMissing != 0 {
				t.Fatalf("included=%d missing=%d", m.Contents.AttachmentsIncluded, m.Contents.AttachmentsMissing)
			}
			target := openDurableArtifactBackupDB(t)
			if c.contents != nil {
				seedWorkspace(t, target)
				rightsExec(t, target, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-owner','`+ws+`','u_admin','OWNER')`)
			}
			root := t.TempDir()
			opts := backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: root}
			if c.fork {
				opts.AsWorkspace = "gallery-fork"
			}
			res, err := backup.RestoreConfirmed(t.Context(), target, opts)
			if err != nil {
				t.Fatal(err)
			}
			if res.AttachmentsRestored != 1 || res.AttachmentsMissing != 0 {
				t.Fatalf("restored=%d missing=%d", res.AttachmentsRestored, res.AttachmentsMissing)
			}
			var key artifacts.VersionKey
			if err = target.QueryRow(`SELECT workspace_id,id FROM pages WHERE slug='gallery'`).Scan(&key.WorkspaceID, &key.PageID); err != nil {
				t.Fatal(err)
			}
			if (key.WorkspaceID != ws) != c.fork {
				t.Fatalf("workspace %q, fork=%v", key.WorkspaceID, c.fork)
			}
			view, err := artifacts.NewVersionStore(target, artifacts.VersionOptions{Enabled: true}).ViewFiles(t.Context(), key, 0, func(context.Context, *sql.Tx) (string, artifacts.VersionSelection, error) {
				return "u_admin", artifacts.VersionSelection{}, nil
			})
			if err != nil || view.Version != 2 || len(view.Files) != 1 || view.Files[0].Path != "photos/a.jpg" || view.Files[0].SHA256 != sha || view.Files[0].Size != int64(len(content)) {
				t.Fatalf("restored list %+v %v", view, err)
			}
			if c.fork && view.Files[0].SourceCrewID == "c_alpha" {
				t.Error("fork still names the source workspace's crew")
			}
			// Users keep their ids in a fork; an erasure looks for this one.
			if got := artifactFileAdder(t, target, key.PageID); got != "u_admin" {
				t.Errorf("restored file names %q as the person who added it", got)
			}
			got, err := os.ReadFile(filepath.Join(root, "attachments", key.WorkspaceID, sha[:2], sha))
			if err != nil || !bytes.Equal(got, content) {
				t.Fatalf("restored bytes %v %v", got, err)
			}
		})
	}
}

func TestArtifactFilesMissingFromDiskAreReported(t *testing.T) {
	path, _, _, _, m := artifactFilesBundle(t, false, nil)
	if m.Contents.AttachmentsIncluded != 0 || m.Contents.AttachmentsMissing != 1 || !slices.ContainsFunc(m.Contents.Incomplete, func(i backup.IncompleteItem) bool {
		return i.Kind == backup.IncompleteAttachmentMissing && i.Count == 1
	}) {
		t.Fatalf("gap not recorded: %+v", m.Contents)
	}
	res, err := backup.RestoreConfirmed(t.Context(), openDurableArtifactBackupDB(t), backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if res.AttachmentsMissing != 1 {
		t.Fatalf("restore reported %d missing", res.AttachmentsMissing)
	}
}

// Why the file lists need no FormatVersion bump: a bundle that can carry them
// records the migration that made their tables, and a reader without it
// refuses the bundle before writing anything instead of dropping the rows.
func TestArtifactFilesBundleIsRefusedWithoutTheirMigration(t *testing.T) {
	path, _, _, _, m := artifactFilesBundle(t, true, nil)
	if !slices.Contains(m.SchemaMigrationVersions, artifactFilesMigration) {
		t.Fatal("the bundle does not record the migration")
	}
	older := openDurableArtifactBackupDB(t)
	for _, q := range []string{`DROP TABLE artifact_version_files`, `DROP TABLE artifact_file_blobs`} {
		if _, err := older.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := older.Exec(`DELETE FROM _migrations WHERE version=?`, artifactFilesMigration); err != nil {
		t.Fatal(err)
	}
	_, err := backup.RestoreConfirmed(t.Context(), older, backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: t.TempDir()})
	if !errors.Is(err, backup.ErrSchemaTooOld) {
		t.Fatalf("restore = %v, want ErrSchemaTooOld", err)
	}
	var pages int
	if err = older.QueryRow(`SELECT count(*) FROM pages WHERE slug='gallery'`).Scan(&pages); err != nil || pages != 0 {
		t.Fatalf("a refused restore wrote %d pages (%v)", pages, err)
	}
}

func artifactFileAdder(t *testing.T, db *sql.DB, page string) (user string) {
	t.Helper()
	if err := db.QueryRow(`SELECT coalesce(source_user_id,'') FROM artifact_version_files WHERE page_id=? AND version=2`, page).Scan(&user); err != nil {
		t.Fatal(err)
	}
	return user
}

// The target knows the same person by another id. The restored files must name
// that id, or erasing the person there would leave their origin behind.
func TestArtifactFilesFollowThePersonToAnotherInstance(t *testing.T) {
	path, _, _, _, _ := artifactFilesBundle(t, true, nil)
	target := openDurableArtifactBackupDB(t)
	if _, err := target.Exec(`INSERT INTO users(id,email,full_name) VALUES('u_target','admin@e2e.test','Admin')`); err != nil {
		t.Fatal(err)
	}
	actor := artifactFilesActor
	actor.UserID = "u_target"
	if _, err := backup.RestoreConfirmed(t.Context(), target, backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: actor, AttachmentRoot: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	var owner, page string
	if err := target.QueryRow(`SELECT id,owner_user_id FROM pages WHERE slug='gallery'`).Scan(&page, &owner); err != nil {
		t.Fatal(err)
	}
	if got := artifactFileAdder(t, target, page); owner != "u_target" || got != "u_target" {
		t.Fatalf("owner %q, file added by %q, want u_target", owner, got)
	}
}

// Photos of an entry ride both kinds of a workspace restore with their bytes,
// and entries stay shown or waiting as they were, also one whose last photo
// was removed.
func TestArtifactEntryPhotosRideWorkspaceBundles(t *testing.T) {
	source := openDurableArtifactBackupDB(t)
	ws := seedWorkspace(t, source)
	content := []byte("a cleaned photo")
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	for _, q := range []string{
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('garden','` + ws + `','garden','Garden','u_admin','{}')`,
		`INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version) VALUES('` + ws + `','garden',1)`,
		`INSERT INTO artifact_data_collections(workspace_id,page_id,name) VALUES('` + ws + `','garden','diary')`,
		`INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at) VALUES('` + ws + `','garden','diary','2026-12-21',1,'{}','agent:a:r','2026-12-21T00:00:00Z'),('` + ws + `','garden','diary','2026-12-22',1,'{}','agent:a:r','2026-12-22T00:00:00Z'),('` + ws + `','garden','diary','2026-12-20',1,'{}','agent:a:r','2026-12-20T00:00:00Z')`,
		`INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES('` + ws + `','garden','` + sha + `',15)`,
		`INSERT INTO artifact_entry_photos SELECT workspace_id,page_id,collection,id,0,'` + sha + `',9,6,'` + sha + `',9,6,'image/jpeg','Beds','agent:a:r',updated_at,NULL FROM artifact_data_documents WHERE id<>'2026-12-20'`,
		`UPDATE artifact_data_documents SET awaits_show=id<>'2026-12-21',shown_at=iif(id='2026-12-21','2026-12-21T01:00:00Z',NULL),shown_by_user_id=iif(id='2026-12-21','u_admin',NULL)`,
		`UPDATE artifact_data_documents SET client_state='hidden' WHERE id='2026-12-22'`,
		`INSERT INTO artifact_data_collections(workspace_id,page_id,name,hidden_from_clients) VALUES('` + ws + `','garden','work',1)`,
		`UPDATE artifact_data_collections SET version_floor=7`,
		// Clients see an earlier form of it, with a photo the entry has too.
		`UPDATE artifact_data_documents SET client_state='pending' WHERE id='2026-12-20'`,
		`INSERT INTO artifact_entry_approved VALUES('` + ws + `','garden','diary','2026-12-20','{"title":"Before"}',1)`,
		`INSERT INTO artifact_entry_approved_photos VALUES('` + ws + `','garden','diary','2026-12-20',0,'` + sha + `',9,6,'` + sha + `',9,6,'image/jpeg','Earlier')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('garden-chat','` + ws + `',(SELECT id FROM agents LIMIT 1),'u_admin')`,
		`INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,sha256,width,height,small_sha256,small_width,small_height,media_type,alt,agent_id,run_id,chat_id,human_user_id,proposed_at) SELECT 'prop','` + ws + `','garden','diary','2026-12-23','photo',1,'{}','` + sha + `',9,6,'` + sha + `',9,6,'image/jpeg','Pond',agent_id,'r',id,'u_admin','2026-12-23T00:00:00Z' FROM chats WHERE id='garden-chat'`,
		// Proposed by a person who left, in a chat that is deleted since.
		`INSERT INTO users(id,email) VALUES('u_left','left@example.test')`,
		`INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,run_id,human_user_id,proposed_at) VALUES('left','` + ws + `','garden','diary','2026-12-19','text',1,'{}','r','u_left','2026-12-23T00:00:00Z')`,
	} {
		if _, err := source.Exec(q); err != nil {
			t.Fatalf("%v: %s", err, q)
		}
	}
	root := t.TempDir()
	p := filepath.Join(root, "attachments", ws, sha[:2], sha)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, content, 0o600)); err != nil {
		t.Fatal(err)
	}
	created, err := backup.CreateBackup(t.Context(), source, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Passphrase: "artifact-photos-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, fork := range []string{"", "garden-fork"} {
		target, restored := openDurableArtifactBackupDB(t), t.TempDir()
		if _, err := backup.RestoreConfirmed(t.Context(), target, backup.RestoreOptions{Path: created.Path, Passphrase: "artifact-photos-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: restored, AsWorkspace: fork}); err != nil {
			t.Fatal(err)
		}
		var home, state string
		if err := target.QueryRow(`SELECT p.workspace_id,group_concat(e.id||':'||iif(e.awaits_show,'waits',e.shown_by_user_id)||':'||(SELECT count(*) FROM artifact_entry_photos f WHERE f.page_id=e.page_id AND f.document_id=e.id),' ') FROM (SELECT * FROM artifact_data_documents ORDER BY id) e JOIN pages p ON p.id=e.page_id AND p.workspace_id=e.workspace_id AND p.slug='garden'`).Scan(&home, &state); err != nil {
			t.Fatal(err)
		}
		if (home != ws) != (fork != "") || state != "2026-12-20:waits:0 2026-12-21:u_admin:1 2026-12-22:waits:1" {
			t.Errorf("fork %q: workspace %s, %s", fork, home, state)
		}
		var clients string
		if err := target.QueryRow(`SELECT group_concat(d.id||json_extract(d.value_json,'$.title')||f.alt) FROM artifact_client_documents d JOIN artifact_client_photos f ON f.page_id=d.page_id AND f.document_id=d.id JOIN artifact_data_collections c ON c.page_id=d.page_id AND c.name='work' AND c.hidden_from_clients=1 WHERE d.workspace_id=? AND d.id='2026-12-20'`, home).Scan(&clients); err != nil || clients != "2026-12-20BeforeEarlier" {
			t.Errorf("fork %q: clients see %q %v", fork, clients, err)
		}
		var proposal string
		if err := target.QueryRow(`SELECT v.alt||' '||c.version_floor||' '||(SELECT client_state FROM artifact_data_documents WHERE client_state IS NOT NULL)||' '||v.human_user_id||' '||(SELECT count(*) FROM chats h JOIN agents a ON a.id=h.agent_id WHERE h.id=v.chat_id AND a.id=v.agent_id AND h.workspace_id=v.workspace_id)
			FROM artifact_entry_proposals v JOIN pages p ON p.id=v.page_id AND p.workspace_id=v.workspace_id JOIN artifact_data_collections c ON c.page_id=p.id AND c.name='diary' WHERE v.kind='photo' AND EXISTS(SELECT 1 FROM artifact_entry_proposals WHERE kind='text' AND human_user_id='u_left')`).Scan(&proposal); err != nil || proposal != "Pond 7 hidden u_admin 1" {
			t.Errorf("fork %q: what waits is %q %v", fork, proposal, err)
		}
		if got, err := os.ReadFile(filepath.Join(restored, "attachments", home, sha[:2], sha)); err != nil || !bytes.Equal(got, content) {
			t.Errorf("fork %q: bytes %q %v", fork, got, err)
		}
	}
}

// A restore into a workspace in use keeps what is there. What clients saw of an
// entry before comes back neither to one that is there still nor with one that
// was deleted.
func TestARestoreBringsNoEarlierFormBack(t *testing.T) {
	db := openDurableArtifactBackupDB(t)
	ws := seedWorkspace(t, db)
	run := func(queries ...string) {
		t.Helper()
		for _, q := range queries {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%v: %s", err, q)
			}
		}
	}
	sha := strings.Repeat("a", 64)
	row := func(id string) string {
		return `INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at,awaits_show,client_state) VALUES('` + ws + `','garden','diary','` + id + `',1,'{}','x','2026-12-22T00:00:00Z',1,'pending')`
	}
	approved := func(id string) []string {
		return []string{`INSERT INTO artifact_entry_approved VALUES('` + ws + `','garden','diary','` + id + `','{}',0)`,
			`INSERT INTO artifact_entry_approved_photos VALUES('` + ws + `','garden','diary','` + id + `',0,'` + sha + `',9,6,'` + sha + `',9,6,'image/jpeg','Earlier')`}
	}
	run(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-owner','`+ws+`','u_admin','OWNER')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('garden','`+ws+`','garden','Garden','u_admin','{}')`,
		`INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version) VALUES('`+ws+`','garden',1)`,
		`INSERT INTO artifact_data_collections(workspace_id,page_id,name) VALUES('`+ws+`','garden','diary')`,
		`INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES('`+ws+`','garden','`+sha+`',15)`)
	for _, id := range []string{"deleted", "hidden", "photo", "shown", "was hidden", "waits"} {
		run(row(id))
	}
	for _, id := range []string{"deleted", "hidden", "waits"} {
		run(approved(id)...)
	}
	run(`UPDATE artifact_data_documents SET awaits_show=0,client_state=NULL WHERE id IN ('photo','shown')`,
		`UPDATE artifact_data_documents SET shown_at='2026-12-22T00:00:00Z',shown_by_user_id='u_admin' WHERE id='shown'`,
		`UPDATE artifact_data_documents SET client_state='hidden' WHERE id='was hidden'`,
		`INSERT INTO artifact_entry_photos SELECT workspace_id,page_id,collection,id,0,'`+sha+`',9,6,'`+sha+`',9,6,'image/jpeg','Team','x',updated_at,NULL FROM artifact_data_documents WHERE id='shown'`,
		`INSERT INTO artifact_entry_photos VALUES('`+ws+`','garden','diary','photo',0,'`+sha+`',9,6,'`+sha+`',9,6,'image/jpeg','Earlier','x','2026-12-22T00:00:00Z',NULL)`)
	created, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Passphrase: "artifact-photos-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	look := func(db *sql.DB) (out string) {
		t.Helper()
		if err := db.QueryRow(`SELECT 'clients '||COALESCE((SELECT group_concat(id) FROM (SELECT id FROM artifact_client_documents ORDER BY id)),'')||', forms '||(SELECT count(*) FROM artifact_entry_approved)||', client photos '||(SELECT count(*) FROM artifact_client_photos)
			||', photos '||COALESCE((SELECT group_concat(document_id) FROM (SELECT document_id FROM artifact_entry_photos ORDER BY 1)),'')||', files '||(SELECT count(*) FROM artifact_file_blobs)
			||', '||(SELECT group_concat(id||' '||COALESCE(client_state,'seen')) FROM (SELECT id,client_state FROM artifact_data_documents ORDER BY id))`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	restore := func(db *sql.DB) string {
		t.Helper()
		if _, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Passphrase: "artifact-photos-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		return look(db)
	}
	// The owner hides one entry, takes the photo of another, puts a third back
	// before clients saw any of it, and deletes three. The App is here, so a
	// restore changes nothing of that.
	run(`UPDATE artifact_data_documents SET client_state='hidden' WHERE id='hidden'`, `DELETE FROM artifact_entry_photos`, `DELETE FROM artifact_entry_approved`,
		`DELETE FROM artifact_data_documents WHERE id IN ('deleted','shown','was hidden')`)
	before := look(db)
	if !strings.Contains(before, ", hidden hidden,photo seen,waits pending") {
		t.Fatalf("the owner left %s", before)
	}
	for range 2 {
		if got := restore(db); got != before {
			t.Errorf("restored\n%s, want\n%s", got, before)
		}
	}
	// An App that comes with the restore is as it was.
	want := "clients deleted,hidden,photo,shown,waits, forms 3, client photos 5, photos photo,shown, files 1, deleted pending,hidden pending,photo seen,shown seen,waits pending,was hidden hidden"
	if got := restore(openDurableArtifactBackupDB(t)); got != want {
		t.Errorf("restored elsewhere\n%s, want\n%s", got, want)
	}
	// A deleted App comes back to its owner alone: clients see nothing of it.
	run(`DELETE FROM pages WHERE id='garden'`)
	want = "clients , forms 3, client photos 0, photos photo,shown, files 1, deleted pending,hidden pending,photo seen,shown seen,waits pending,was hidden hidden"
	if got := restore(db); got != want {
		t.Errorf("a deleted App\n%s, want\n%s", got, want)
	}
}
