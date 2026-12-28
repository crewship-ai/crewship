package database

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// filesRig is an installation whose files are not beside its database.
type filesRig struct {
	t                *testing.T
	db, snapshot     string
	options          SnapshotFileOptions
	storage, ws, wsH string
}

func newFilesRig(t *testing.T) *filesRig {
	t.Helper()
	db, snapshot := accessFixture(t)
	root := t.TempDir()
	r := &filesRig{t: t, db: db, snapshot: snapshot, ws: "w1", wsH: hexDigest("w1")}
	r.options = SnapshotFileOptions{Storage: filepath.Join(root, "output"), Memory: filepath.Join(root, "memory"), Pages: filepath.Join(root, "pages")}
	r.storage = r.options.Storage
	for _, dir := range []string{r.options.Storage, r.options.Memory, r.options.Pages} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	return r
}

func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func (r *filesRig) write(root, name, content string) {
	r.t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	require.NoError(r.t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(r.t, os.WriteFile(file, []byte(content), 0o640))
}

func blobPath(ws, content string) string {
	d := digestOf(content)
	return "attachments/" + ws + "/" + d[:2] + "/" + d
}

func attach(id, ws, chat, state, storage, key, content string) string {
	return fmt.Sprintf(`INSERT INTO attachments(id,workspace_id,owner_type,chat_id,filename,content_type,size_bytes,sha256,storage_key,state,storage)
		VALUES('%s','%s','chat','%s','%s','text/plain',%d,'%s','%s','%s','%s');`, id, ws, chat, id, len(content), digestOf(content), key, state, storage)
}

func (r *filesRig) restore() (SnapshotRestore, error) {
	return RestoreSnapshotWithFiles(r.db, r.snapshot, r.options)
}

// aside lists what is in the copy, without its list.
func (r *filesRig) aside(dir string) []string {
	r.t.Helper()
	var names []string
	require.NoError(r.t, filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		require.NoError(r.t, err)
		info, err := entry.Info()
		require.NoError(r.t, err)
		if runtime.GOOS != "windows" {
			require.Zero(r.t, info.Mode().Perm()&0o077, "%s is readable by others", name)
		}
		if rel, _ := filepath.Rel(dir, name); !entry.IsDir() && rel != snapshotFilesManifest {
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	}))
	sort.Strings(names)
	return names
}

func (r *filesRig) sets() []string {
	r.t.Helper()
	found, err := filepath.Glob(r.db + snapshotFilesInfix + "*")
	require.NoError(r.t, err)
	return found
}

// Every kind of file that the older server deletes is copied, and nothing that
// it keeps.
func TestRestoreSnapshotCopiesTheFilesTheOlderServerDeletes(t *testing.T) {
	r := newFilesRig(t)
	both := attach("at-both", "w1", "ch1", "stored", "blob", "", "in both")
	execAt(t, r.db, both)
	execAt(t, r.snapshot, both+attach("at-pending", "w1", "ch1", "pending", "output", "c1/agent/attachments/ch1/p.txt", "finished later"))
	page := func(content, commit string) string {
		return fmt.Sprintf(`INSERT INTO page_project_revisions(page_id,revision,source_digest,created_at,git_commit) VALUES('pg1',%d,'%s','2026-12-01','%s');`, len(content), digestOf(content), commit)
	}
	execAt(t, r.db, page("source", "c0ffee")+page("source two", "c0ffee2"))
	execAt(t, r.snapshot, page("source", "c0ffee"))
	execAt(t, r.db, `INSERT INTO workspaces(id,name,slug) VALUES('w2','Other','other');
		INSERT INTO agents(id,workspace_id,name,slug) VALUES('a2','w2','Agent','agent2'); INSERT INTO chats(id,workspace_id,agent_id) VALUES('ch2','w2','a2');
		INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at) VALUES('r1','w1','p1','routine','completed','2026-12-20');`+
		attach("at-new", "w1", "ch1", "stored", "blob", "", "new")+attach("at-same", "w1", "ch1", "stored", "blob", "", "new")+
		attach("at-other", "w2", "ch2", "stored", "blob", "", "new")+
		attach("at-pending", "w1", "ch1", "stored", "output", "c1/agent/attachments/ch1/p.txt", "finished later")+
		attach("at-output", "w1", "ch1", "stored", "output", "c1/agent/attachments/ch1/new.txt", "stays")+
		attach("at-upload", "w1", "ch1", "pending", "blob", "", "never finished")+
		fmt.Sprintf(`PRAGMA foreign_keys=OFF; INSERT INTO pipeline_run_artifacts(id,run_id,step_execution_id,kind,label,state,sha256,created_at) VALUES('ra','r1','s1','file','f','stored','%s','2026-12-20'),('rb','r1','s1','file','g','stored','%s','2026-12-20');
		INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES('w1','pg1','%s',1);
		INSERT INTO memory_versions(id,workspace_id,path,tier,sha256,bytes,payload_ref) VALUES('mv','w1','a','agent','%s',1,'x');
		INSERT INTO page_project_builds(id,page_id,source_revision,source_digest,state,artifact_digest,created_at) VALUES('bu','pg1',1,'%s','ready','%s','2026-12-20');`,
			digestOf("routine"), digestOf("new"), digestOf("artifact"), digestOf("memory"), digestOf("source"), digestOf("built")))
	for _, content := range []string{"in both", "new", "routine", "artifact", "never finished"} {
		r.write(r.storage, blobPath("w1", content), content)
	}
	r.write(r.storage, blobPath("w2", "new"), "new")
	r.write(r.storage, "c1/agent/attachments/ch1/p.txt", "finished later")
	r.write(r.storage, "c1/agent/attachments/ch1/new.txt", "stays")
	memory := digestOf("memory")
	r.write(r.options.Memory, "versions/"+memory[:2]+"/"+memory, "memory")
	r.write(r.options.Pages, r.wsH+"/"+digestOf("source")+".yaml", "source")
	r.write(r.options.Pages, r.wsH+"/"+digestOf("source two")+".yaml", "source two")
	r.write(r.options.Pages, "artifacts/"+r.wsH+"/"+digestOf("built")+".json", "built")
	repo := r.wsH + "/git/" + hexDigest("pg1")
	r.write(r.options.Pages, repo+"/HEAD", "ref: refs/heads/main\n")
	require.NoError(t, os.MkdirAll(filepath.Join(r.options.Pages, filepath.FromSlash(repo), "refs", "tags"), 0o755))
	before := treeOf(t, filepath.Dir(r.storage))

	plan, err := PlanSnapshotFiles(r.db, r.snapshot, r.options)
	require.NoError(t, err)
	require.Empty(t, r.sets(), "looking must not copy")
	restored, err := r.restore()
	require.NoError(t, err)

	want := []string{
		"memory/versions/" + memory[:2] + "/" + memory,
		"pages/" + repo + "/HEAD",
		"pages/" + r.wsH + "/" + digestOf("source") + ".yaml", // also in the snapshot, but the older server can drop that revision
		"pages/" + r.wsH + "/" + digestOf("source two") + ".yaml",
		"pages/artifacts/" + r.wsH + "/" + digestOf("built") + ".json",
		"storage/c1/agent/attachments/ch1/p.txt",
		"storage/" + blobPath("w1", "artifact"), "storage/" + blobPath("w1", "new"), "storage/" + blobPath("w1", "routine"), "storage/" + blobPath("w2", "new"),
	}
	sort.Strings(want)
	require.Equal(t, want, r.aside(restored.Files.Dir))
	require.DirExists(t, filepath.Join(restored.Files.Dir, "pages", filepath.FromSlash(repo), "refs", "tags"), "an empty directory of a repository is kept")
	require.Equal(t, []SnapshotFileItems{{kindAttachments, 4}, {kindRoutines, 2}, {kindArtifacts, 1}, {kindMemory, 1}, {kindPages, 1}}, restored.Files.Items)
	require.Equal(t, len(want), restored.Files.Files, "a shared file counts once in each workspace")
	require.Equal(t, plan.Items, restored.Files.Items)
	require.Equal(t, plan.Bytes, restored.Files.Bytes)
	require.Empty(t, restored.Files.Missing)
	require.Equal(t, before, treeOf(t, filepath.Dir(r.storage)), "the files of the server stay as they were, with their modes")
	record, err := os.ReadFile(restored.Record)
	require.NoError(t, err)
	require.Contains(t, string(record), filepath.Base(restored.Files.Dir))
}

func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		require.NoError(t, err)
		info, err := entry.Info()
		require.NoError(t, err)
		out[name] = info.Mode().String()
		if entry.Type().IsRegular() {
			data, err := os.ReadFile(name)
			require.NoError(t, err)
			out[name] += string(data)
		}
		return nil
	}))
	return out
}

// newFile gives the current database one attachment that the snapshot lacks.
func (r *filesRig) newFile(content string) string {
	r.t.Helper()
	execAt(r.t, r.db, attach("at-"+digestOf(content)[:8], "w1", "ch1", "stored", "blob", "", content))
	name := blobPath("w1", content)
	r.write(r.storage, name, content)
	return filepath.Join(r.storage, filepath.FromSlash(name))
}

// A chat that the snapshot has as started and not sent goes with its whole
// folder, also with what no row names.
func TestRestoreSnapshotCopiesTheFolderOfAChatThatWasNotSent(t *testing.T) {
	r := newFilesRig(t)
	for _, path := range []string{r.db, r.snapshot} {
		execAt(t, path, `INSERT INTO chat_start_requests(workspace_id,user_id,client_request_id,agent_id,chat_id) VALUES('w1','u1','x','a1','ch1')`)
	}
	execAt(t, r.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,author_user_id) VALUES('cm','ch1','a1','user','u1'); UPDATE chat_start_requests SET message_id='cm'`)
	r.write(r.storage, "c1/agent/attachments/ch1/deep/no-row.txt", "no row")
	r.write(r.storage, "c1/agent/report.txt", "not in the folder")
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink("/etc/hosts", filepath.Join(r.storage, "c1/agent/attachments/ch1/link")))
	}
	restored, err := r.restore()
	require.NoError(t, err)
	require.Equal(t, []string{"storage/c1/agent/attachments/ch1/deep/no-row.txt"}, r.aside(restored.Files.Dir))
	require.Equal(t, []SnapshotFileItems{{kindChats, 1}}, restored.Files.Items)
	if runtime.GOOS != "windows" {
		require.Equal(t, []string{"storage/c1/agent/attachments/ch1/link"}, restored.Files.Links)
	}
}

// Nothing to lose needs no copy, and no knowledge of where the files are.
func TestRestoreSnapshotWithoutNewFilesMakesNoCopy(t *testing.T) {
	r := newFilesRig(t)
	r.options = SnapshotFileOptions{}
	restored, err := r.restore()
	require.NoError(t, err)
	require.Zero(t, restored.Files.Files)
	require.Empty(t, r.sets())
}

func TestRestoreSnapshotStopsWhenTheFilesCannotBeCopied(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		prepare    func(t *testing.T, r *filesRig, file string)
	}{
		{"no path is configured", "the configuration has no storage.base_path", func(_ *testing.T, r *filesRig, _ string) { r.options.Storage = "" }},
		{"another path is configured", "no file that the current database names is in", func(t *testing.T, r *filesRig, _ string) { r.options.Storage = t.TempDir() }},
		{"the disk is full", "missing", func(t *testing.T, _ *filesRig, _ string) {
			free := freeBytes
			t.Cleanup(func() { freeBytes = free })
			freeBytes = func(string) (int64, error) { return 33 << 20, nil }
		}},
		{"the free space cannot be read", "free space", func(t *testing.T, _ *filesRig, _ string) {
			free := freeBytes
			t.Cleanup(func() { freeBytes = free })
			freeBytes = func(string) (int64, error) { return 0, errors.New("no answer") }
		}},
		{"the file cannot be read", "permission denied", func(t *testing.T, _ *filesRig, file string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("file modes do not stop this user")
			}
			require.NoError(t, os.Chmod(file, 0))
			t.Cleanup(func() { _ = os.Chmod(file, 0o600) })
		}},
		{"a link is in the place of the file", "not a regular file", func(t *testing.T, _ *filesRig, file string) {
			other := filepath.Join(t.TempDir(), "other")
			require.NoError(t, os.WriteFile(other, []byte("new"), 0o600))
			require.NoError(t, os.Remove(file))
			require.NoError(t, os.Symlink(other, file))
		}},
		{"a folder leads out of the store", "escapes", func(t *testing.T, _ *filesRig, file string) {
			other := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(other, filepath.Base(file)), []byte("new"), 0o600))
			require.NoError(t, os.RemoveAll(filepath.Dir(file)))
			require.NoError(t, os.Symlink(other, filepath.Dir(file)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFilesRig(t)
			file := r.newFile("new")
			tc.prepare(t, r, file)
			before, err := os.ReadFile(r.db)
			require.NoError(t, err)
			_, err = r.restore()
			require.ErrorContains(t, err, tc.want)
			after, err := os.ReadFile(r.db)
			require.NoError(t, err)
			require.Equal(t, before, after, "the database must stay")
			require.Empty(t, r.sets())
			stashed, err := filepath.Glob(r.db + ".before-restore-*")
			require.NoError(t, err)
			require.Empty(t, stashed)
		})
	}
}

// A single file that is already gone does not stop the restore: it is named.
func TestRestoreSnapshotNamesFilesThatAreAlreadyGone(t *testing.T) {
	r := newFilesRig(t)
	r.newFile("new")
	gone := r.newFile("gone")
	require.NoError(t, os.Remove(gone))
	require.NoError(t, os.WriteFile(filepath.Join(r.storage, filepath.FromSlash(blobPath("w1", "new"))), []byte("changed"), 0o600))
	execAt(t, r.snapshot, attach("at-old", "w1", "ch1", "stored", "blob", "", "old"))
	execAt(t, r.db, attach("at-old", "w1", "ch1", "stored", "blob", "", "old"))
	restored, err := r.restore()
	require.NoError(t, err)
	require.Equal(t, []string{"storage/" + blobPath("w1", "gone")}, restored.Files.Missing)
	require.Equal(t, []string{"storage/" + blobPath("w1", "new")}, restored.Files.Damaged, "content that does not match is copied and named")
	require.Equal(t, 1, restored.Files.NoFile, "an attachment of the snapshot has no file")

	r = newFilesRig(t)
	require.NoError(t, os.Remove(r.newFile("gone")))
	r.options.MissingChecked = true
	restored, err = r.restore()
	require.NoError(t, err, "somebody checked that the path is right")
	require.Len(t, restored.Files.Missing, 1)
}

// An attempt that ended before the swap leaves its copy. The next one checks it
// and uses it again, also after SQLite wrote its WAL back.
func TestRestoreSnapshotUsesTheCopyOfAnInterruptedAttempt(t *testing.T) {
	r := newFilesRig(t)
	r.newFile("new")
	first, err := putFilesAside(r.db, r.snapshot, r.options)
	require.NoError(t, err)
	execAt(t, r.db, `PRAGMA journal_mode=WAL; PRAGMA wal_checkpoint(TRUNCATE); VACUUM`)
	for _, killed := range []string{first.Dir, r.db + snapshotFilesInfix + strings.Repeat("0", 16)} {
		require.NoError(t, os.MkdirAll(killed+".partial", 0o700)) // other attempts were killed while they copied
	}
	restored, err := r.restore()
	require.NoError(t, err)
	require.Equal(t, first.Dir, restored.Files.Dir)
	require.Equal(t, []string{"storage/" + blobPath("w1", "new")}, r.aside(first.Dir))
	require.Equal(t, []string{first.Dir}, r.sets(), "nothing of the killed attempts is left")
}

// The room for the database is counted every time, and a copy that a killed
// attempt left does not stand in the way.
func TestRestoreSnapshotCountsTheRoomEveryTime(t *testing.T) {
	free := freeBytes
	t.Cleanup(func() { freeBytes = free })
	none := func(string) (int64, error) { return 1 << 20, nil }

	t.Run("without files", func(t *testing.T) {
		freeBytes = free
		r := newFilesRig(t)
		freeBytes = none
		_, err := r.restore()
		require.ErrorContains(t, err, "not enough free space")
	})
	t.Run("with the copy of an earlier attempt", func(t *testing.T) {
		freeBytes = free
		r := newFilesRig(t)
		r.newFile("new")
		_, err := putFilesAside(r.db, r.snapshot, r.options)
		require.NoError(t, err)
		freeBytes = none
		_, err = r.restore()
		require.ErrorContains(t, err, "not enough free space")
		require.Len(t, r.sets(), 1)
	})
	t.Run("after a killed attempt", func(t *testing.T) {
		freeBytes = free
		r := newFilesRig(t)
		r.newFile("new")
		partial := r.db + snapshotFilesInfix + strings.Repeat("1", 16) + ".partial"
		require.NoError(t, os.MkdirAll(partial, 0o700))
		freeBytes = func(string) (int64, error) {
			if _, err := os.Stat(partial); err == nil {
				return 1 << 20, nil
			}
			return 1 << 40, nil
		}
		_, err := r.restore()
		require.NoError(t, err)
	})
}

// A page whose files are gone is named, and a wrong path stops the restore.
func TestRestoreSnapshotNamesMissingFilesOfPages(t *testing.T) {
	r := newFilesRig(t)
	row := `INSERT INTO page_project_revisions(page_id,revision,source_digest,created_at,git_commit) VALUES('pg1',1,'` + digestOf("source") + `','2026-12-01','c0ffee');`
	execAt(t, r.db, row)
	execAt(t, r.snapshot, row)
	_, err := r.restore()
	var stop *SnapshotStoreError
	require.ErrorAs(t, err, &stop)
	require.Equal(t, storePages, stop.Store)

	r.write(r.options.Pages, r.wsH+"/"+digestOf("source")+".yaml", "changed")
	restored, err := r.restore()
	require.NoError(t, err)
	require.Equal(t, []string{"pages/" + r.wsH + "/git/" + hexDigest("pg1")}, restored.Files.Missing)
	require.Empty(t, restored.Files.Damaged, "the name of a page's file is not a digest of its bytes")
}

// The same rows with another file are another copy, never the old one.
func TestRestoreSnapshotDoesNotTrustAnOldCopy(t *testing.T) {
	r := newFilesRig(t)
	file := r.newFile("new")
	first, err := putFilesAside(r.db, r.snapshot, r.options)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("NEW"), 0o600))
	restored, err := r.restore()
	require.NoError(t, err)
	require.NotEqual(t, first.Dir, restored.Files.Dir)
	data, err := os.ReadFile(filepath.Join(restored.Files.Dir, "storage", filepath.FromSlash(blobPath("w1", "new"))))
	require.NoError(t, err)
	require.Equal(t, "NEW", string(data))

	for name, damage := range map[string]func(t *testing.T, dir string){
		"changed": func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "storage", filepath.FromSlash(blobPath("w1", "new"))), []byte("BAD"), 0o600))
		},
		"incomplete": func(t *testing.T, dir string) { require.NoError(t, os.RemoveAll(filepath.Join(dir, "storage"))) },
		"without list": func(t *testing.T, dir string) {
			require.NoError(t, os.Remove(filepath.Join(dir, snapshotFilesManifest)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newFilesRig(t)
			r.newFile("new")
			first, err := putFilesAside(r.db, r.snapshot, r.options)
			require.NoError(t, err)
			damage(t, first.Dir)
			_, err = r.restore()
			require.ErrorContains(t, err, "is not complete")
			require.Contains(t, column(t, r.db, `SELECT id FROM attachments`), "at-", "the database must stay")
		})
	}
}

// The list says what every file must be.
func TestSnapshotFilesListMatchesTheFiles(t *testing.T) {
	r := newFilesRig(t)
	r.newFile("new")
	copied, err := putFilesAside(r.db, r.snapshot, r.options)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(copied.Dir, snapshotFilesManifest))
	require.NoError(t, err)
	var list filesManifest
	require.NoError(t, json.Unmarshal(data, &list))
	require.Len(t, list.Files, 1)
	require.Equal(t, storedFile{Store: storeStorage, Path: blobPath("w1", "new"), Size: 3, SHA256: digestOf("new")}, list.Files[0])
}

// The older server cleans the folder of attachments, so a copy there is lost.
func TestRestoreSnapshotDoesNotCopyIntoACleanedFolder(t *testing.T) {
	r := newFilesRig(t)
	r.newFile("new")
	r.options.Pages = filepath.Dir(r.db)
	_, err := r.restore()
	require.ErrorContains(t, err, "where the older server deletes files")
}

// The copied repository of a page opens and has its history.
func TestRestoreSnapshotCopiesARepositoryThatOpens(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	r := newFilesRig(t)
	repo := filepath.Join(r.options.Pages, r.wsH, "git", hexDigest("pg1"))
	git := func(dir string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.test"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return strings.TrimSpace(string(out))
	}
	require.NoError(t, os.MkdirAll(repo, 0o755))
	git(repo, "init", "-q", "--bare")
	tree := git(repo, "write-tree")
	commit := git(repo, "commit-tree", tree, "-m", "first")
	git(repo, "update-ref", "refs/checkpoints/"+commit, commit)
	execAt(t, r.db, fmt.Sprintf(`INSERT INTO page_project_revisions(page_id,revision,source_digest,created_at,git_commit) VALUES('pg1',1,'%s','2026-12-20','%s')`, digestOf("source"), commit))
	r.write(r.options.Pages, r.wsH+"/"+digestOf("source")+".yaml", "source")
	restored, err := r.restore()
	require.NoError(t, err)
	copied := filepath.Join(restored.Files.Dir, "pages", r.wsH, "git", hexDigest("pg1"))
	git(copied, "fsck", "--strict")
	require.Equal(t, commit, git(copied, "rev-parse", "refs/checkpoints/"+commit))
}
