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
			}
			root := t.TempDir()
			opts := backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: root}
			if c.fork {
				opts.AsWorkspace = "gallery-fork"
			}
			res, err := backup.RestoreBackup(t.Context(), target, opts)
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
	res, err := backup.RestoreBackup(t.Context(), openDurableArtifactBackupDB(t), backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: t.TempDir()})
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
	_, err := backup.RestoreBackup(t.Context(), older, backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: artifactFilesActor, AttachmentRoot: t.TempDir()})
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
	if _, err := backup.RestoreBackup(t.Context(), target, backup.RestoreOptions{Path: path, Passphrase: "artifact-files-roundtrip-passphrase", Actor: actor, AttachmentRoot: t.TempDir()}); err != nil {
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
