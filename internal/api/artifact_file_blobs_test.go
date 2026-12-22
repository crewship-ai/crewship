package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/diskusage"
)

// artifactFilesFixture is an attachment fixture plus one published artifact.
func artifactFilesFixture(t *testing.T) (attachFixture, func(base int64) func([]artifacts.AttachedFile) error) {
	t.Helper()
	f := newAttachmentFixture(t)
	db := f.h.db
	var owner string
	if err := db.QueryRow(`SELECT id FROM users LIMIT 1`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page-files',?,'files','Files',?,'{}')`, f.wsID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,actor,created_at) VALUES(?,'page-files',1,'{"entry_point":"index.html","files":{}}',?,'2026-12-22T00:00:00Z')`, f.wsID, owner); err != nil {
		t.Fatal(err)
	}
	// The rows are written directly: this package's test database runs below
	// the FULL durability the version store insists on.
	commit := func(base int64) func([]artifacts.AttachedFile) error {
		return func(files []artifacts.AttachedFile) error {
			for _, file := range files {
				if _, err := db.Exec(`INSERT OR IGNORE INTO artifact_file_blobs VALUES(?,'page-files',?,?)`, f.wsID, file.SHA256, file.Size); err != nil {
					return err
				}
				if _, err := db.Exec(`INSERT INTO artifact_version_files(workspace_id,page_id,version,path,sha256,media_type) VALUES(?,'page-files',?,?,?,?)`, f.wsID, base, file.Path, file.SHA256, file.MediaType); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return f, commit
}

func stageOf(t *testing.T, f attachFixture) *artifactFileStage {
	t.Helper()
	s, err := newArtifactFileStage(f.h.db, nil, f.storage, f.wsID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.discard)
	return s
}

func storedNames(t *testing.T, f attachFixture) (blobs, temps int) {
	t.Helper()
	_ = filepath.WalkDir(filepath.Join(f.storage, "attachments"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if strings.HasPrefix(d.Name(), ".tmp-") {
				temps++
			} else {
				blobs++
			}
		}
		return nil
	})
	return
}

func TestArtifactFilesSurviveTheSweepUntilTheirPageIsDeleted(t *testing.T) {
	f, commit := artifactFilesFixture(t)
	s := stageOf(t, f)
	content := []byte{0xff, 0xd8, 0, 1, 2, 0xff}
	for _, name := range []string{"a.jpg", "copy.jpg"} {
		if err := s.add(t.Context(), artifacts.AttachedFile{Path: name, MediaType: "image/jpeg"}, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.publish(t.Context(), commit(1)); err != nil {
		t.Fatal(err)
	}
	sha := attachmentDigest(content)
	if n, err := reclaimAttachmentBlobs(t.Context(), f.h.db, f.storage, f.wsID); err != nil || n != 0 {
		t.Fatalf("sweep removed %d live files: %v", n, err)
	}
	if got, err := readAttachmentBlob(f.storage, f.wsID, sha); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("stored bytes %v %v", got, err)
	}
	if blobs, temps := storedNames(t, f); blobs != 1 || temps != 0 {
		t.Fatalf("blobs=%d temps=%d, want 1 and 0", blobs, temps)
	}
	if _, err := f.h.db.Exec(`DELETE FROM pages WHERE id='page-files'`); err != nil {
		t.Fatal(err)
	}
	if n, err := reclaimAttachmentBlobs(t.Context(), f.h.db, f.storage, f.wsID); err != nil || n != 1 {
		t.Fatalf("sweep after page delete = %d %v, want 1", n, err)
	}
}

// sweepWaitsForLock reports whether some goroutine is parked on a blob lock
// inside the attachment sweep.
func sweepWaitsForLock() bool {
	buf := make([]byte, 4<<20)
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if strings.Contains(header, "sync.Mutex.Lock") && strings.Contains(g, "reclaimAttachmentBlobs") {
			return true
		}
	}
	return false
}

func TestArtifactFilesSweepWaitsForThePublication(t *testing.T) {
	f, commit := artifactFilesFixture(t)
	s := stageOf(t, f)
	if err := s.add(t.Context(), artifacts.AttachedFile{Path: "a.jpg", MediaType: "image/jpeg"}, strings.NewReader("in flight")); err != nil {
		t.Fatal(err)
	}
	// Staged but unpublished: the sweep leaves the young copy alone.
	if n, err := reclaimAttachmentBlobs(t.Context(), f.h.db, f.storage, f.wsID); err != nil || n != 0 {
		t.Fatalf("sweep took a staged file: %d %v", n, err)
	}
	swept := make(chan int, 1)
	err := s.publish(t.Context(), func(files []artifacts.AttachedFile) error {
		go func() {
			n, _ := reclaimAttachmentBlobs(context.Background(), f.h.db, f.storage, f.wsID)
			swept <- n
		}()
		// Go on only once the sweep has either finished, which is the bug, or
		// is seen waiting for the lock. No timing decides the result.
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
			select {
			case n := <-swept:
				return fmt.Errorf("the sweep ran between the file and its row and removed %d", n)
			default:
			}
			if sweepWaitsForLock() {
				return commit(1)(files)
			}
			if time.Now().After(deadline) {
				return errors.New("the sweep neither finished nor reached the lock")
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := <-swept; n != 0 {
		t.Fatalf("sweep removed %d published files", n)
	}
}

func TestArtifactFilesFailedPublicationLeavesNothing(t *testing.T) {
	f, _ := artifactFilesFixture(t)
	// A file some other owner already uses must survive the cleanup.
	shared := []byte("also an issue attachment\n")
	upload(t, f, "kept.log", shared)
	s := stageOf(t, f)
	for name, body := range map[string][]byte{"shared.txt": shared, "new.txt": []byte("new")} {
		if err := s.add(t.Context(), artifacts.AttachedFile{Path: name, MediaType: "text/plain"}, bytes.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.publish(t.Context(), func([]artifacts.AttachedFile) error { return artifacts.ErrVersionConflict }); !errors.Is(err, artifacts.ErrVersionConflict) {
		t.Fatalf("publish = %v", err)
	}
	if blobs, temps := storedNames(t, f); blobs != 1 || temps != 0 {
		t.Fatalf("blobs=%d temps=%d, want only the shared one", blobs, temps)
	}
	if _, err := readAttachmentBlob(f.storage, f.wsID, attachmentDigest(shared)); err != nil {
		t.Fatalf("another owner's file is gone: %v", err)
	}
}

func TestArtifactFilesStageLimitsAndCancellation(t *testing.T) {
	f, _ := artifactFilesFixture(t)
	s := stageOf(t, f)
	file := artifacts.AttachedFile{Path: "a.bin", MediaType: "application/octet-stream"}
	zeros := func(n int64) io.Reader { return io.LimitReader(zeroReader{}, n) }
	if err := s.add(t.Context(), file, zeros(artifacts.MaxAttachedFileBytes+1)); !errors.Is(err, artifacts.ErrAttachedFileQuota) {
		t.Fatalf("oversized file: %v", err)
	}
	for range 2 {
		if err := s.add(t.Context(), file, zeros(artifacts.MaxAttachedFileBytes)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.add(t.Context(), file, zeros(1)); !errors.Is(err, artifacts.ErrAttachedFileQuota) {
		t.Fatalf("import over its total: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.add(ctx, file, zeros(1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled copy: %v", err)
	}
	s.discard()
	if blobs, temps := storedNames(t, f); blobs+temps != 0 {
		t.Fatalf("discard left %d files", blobs+temps)
	}
	if _, err := newArtifactFileStage(f.h.db, nil, f.storage, "../other"); err == nil {
		t.Fatal("unsafe workspace accepted")
	}
	previous := artifactFilesDiskUsage
	t.Cleanup(func() { artifactFilesDiskUsage = previous })
	artifactFilesDiskUsage = func(string) (diskusage.Stats, error) {
		return diskusage.Stats{FreeBytes: artifactFilesDiskReserve}, nil
	}
	if _, err := newArtifactFileStage(f.h.db, nil, f.storage, f.wsID); !errors.Is(err, errArtifactFilesDisk) {
		t.Fatalf("full volume: %v", err)
	}
}

// A crash can fall between the rename and the commit. No row names the file
// then, and nothing in that process cleans up.
func TestArtifactFilesCrashAroundTheCommit(t *testing.T) {
	f, commit := artifactFilesFixture(t)
	stage := func(body string) *artifactFileStage {
		s := stageOf(t, f)
		if err := s.add(t.Context(), artifacts.AttachedFile{Path: "a.txt", MediaType: "text/plain"}, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		if err := s.place(); err != nil {
			t.Fatal(err)
		}
		return s
	}
	stage("never committed")
	if blobs, _ := storedNames(t, f); blobs != 1 {
		t.Fatalf("blobs=%d before the sweep, want the orphan", blobs)
	}
	if n, err := reclaimAttachmentBlobs(t.Context(), f.h.db, f.storage, f.wsID); err != nil || n != 1 {
		t.Fatalf("sweep after the crash = %d %v, want 1", n, err)
	}
	// Committed just before the crash: the file belongs to a version.
	s := stage("committed")
	if err := commit(1)(s.files); err != nil {
		t.Fatal(err)
	}
	if n, err := reclaimAttachmentBlobs(t.Context(), f.h.db, f.storage, f.wsID); err != nil || n != 0 {
		t.Fatalf("sweep removed %d committed files: %v", n, err)
	}
	if got, err := readAttachmentBlob(f.storage, f.wsID, s.files[0].SHA256); err != nil || string(got) != "committed" {
		t.Fatalf("committed file %q %v", got, err)
	}
}

// The real store under the real publication, on a database with the FULL
// durability it insists on.
func TestArtifactFilesPublishThroughTheVersionStore(t *testing.T) {
	db := gridcraftFullDB(t).DB
	seedInstanceWorkspace(t, db, "ws-files", "2026-01-01 00:00:00")
	seedInstanceUser(t, db, "filer", "filer@ex.com", "ws-files", "OWNER")
	mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page-real','ws-files','real','Real','filer','{}')`)
	store := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true})
	key := artifacts.VersionKey{WorkspaceID: "ws-files", PageID: "page-real"}
	auth := func(context.Context, *sql.Tx) (string, error) { return "filer", nil }
	if _, err := store.Apply(t.Context(), key, artifacts.VersionRequest{EntryPoint: "index.html", Files: map[string]artifacts.VersionFile{"index.html": {Content: []byte("<h1>Real"), MediaType: "text/html"}}}, auth); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	publish := func(base int64, name, body string) (artifacts.FilesReceipt, string, error) {
		s, err := newArtifactFileStage(db, nil, root, "ws-files")
		if err != nil {
			t.Fatal(err)
		}
		defer s.discard()
		if err = s.add(t.Context(), artifacts.AttachedFile{Path: name, MediaType: "text/plain", SourceUserID: "filer"}, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		var receipt artifacts.FilesReceipt
		err = s.publish(t.Context(), func(files []artifacts.AttachedFile) (err error) {
			receipt, err = store.ApplyFiles(t.Context(), key, artifacts.FilesRequest{BaseVersion: base, Add: files}, auth)
			return err
		})
		return receipt, s.files[0].SHA256, err
	}
	receipt, sha, err := publish(1, "a.txt", "first")
	if err != nil || receipt.Version != 2 || receipt.Added != 1 {
		t.Fatalf("publish %+v %v", receipt, err)
	}
	_, stale, err := publish(1, "b.txt", "second")
	if !errors.Is(err, artifacts.ErrVersionConflict) {
		t.Fatalf("stale publication = %v", err)
	}
	if _, err = readAttachmentBlob(root, "ws-files", stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused publication left its file: %v", err)
	}
	if n, err := reclaimAttachmentBlobs(t.Context(), db, root, "ws-files"); err != nil || n != 0 {
		t.Fatalf("sweep removed %d published files: %v", n, err)
	}
	if got, err := readAttachmentBlob(root, "ws-files", sha); err != nil || string(got) != "first" {
		t.Fatalf("published file %q %v", got, err)
	}
	view, err := store.ViewFiles(t.Context(), key, 0, func(context.Context, *sql.Tx) (string, artifacts.VersionSelection, error) {
		return "filer", artifacts.VersionSelection{}, nil
	})
	if err != nil || view.Version != 2 || len(view.Files) != 1 || view.Files[0].SHA256 != sha {
		t.Fatalf("stored list %+v %v", view, err)
	}
}

// A full disk is one answer, whichever step meets it, and leaves nothing.
func TestArtifactFilesFullDiskAtEveryStep(t *testing.T) {
	f, commit := artifactFilesFixture(t)
	file := artifacts.AttachedFile{Path: "a.bin", MediaType: "application/octet-stream"}
	attach := func(body io.Reader) error {
		s, err := newArtifactFileStage(f.h.db, nil, f.storage, f.wsID)
		if err != nil {
			return err
		}
		defer s.discard()
		if err = s.add(t.Context(), file, body); err != nil {
			return err
		}
		return s.publish(t.Context(), commit(1))
	}
	oldMkdir, oldTemp, oldRename := artifactFilesMkdirAll, artifactFilesCreateTemp, artifactFilesRename
	restore := func() {
		artifactFilesMkdirAll, artifactFilesCreateTemp, artifactFilesRename = oldMkdir, oldTemp, oldRename
	}
	t.Cleanup(restore)
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		full := &os.PathError{Op: "write", Path: "x", Err: cause}
		for step, fail := range map[string]func() io.Reader{
			"folder": func() io.Reader {
				artifactFilesMkdirAll = func(string, os.FileMode) error { return full }
				return strings.NewReader("a")
			},
			"temporary file": func() io.Reader {
				artifactFilesCreateTemp = func(string, string) (*os.File, error) { return nil, full }
				return strings.NewReader("a")
			},
			"copy": func() io.Reader { return io.MultiReader(strings.NewReader("a"), failingReader{full}) },
			"blob folder": func() io.Reader {
				artifactFilesMkdirAll = func(name string, mode os.FileMode) error {
					if len(filepath.Base(name)) == 2 {
						return full
					}
					return oldMkdir(name, mode)
				}
				return strings.NewReader("a")
			},
			"rename": func() io.Reader {
				artifactFilesRename = func(string, string) error { return full }
				return strings.NewReader("a")
			},
		} {
			body := fail()
			err := attach(body)
			restore()
			if !errors.Is(err, errArtifactFilesDisk) {
				t.Errorf("%s, %v: %v", step, cause, err)
			}
			if blobs, temps := storedNames(t, f); blobs+temps != 0 {
				t.Errorf("%s, %v: left %d blobs and %d temporary files", step, cause, blobs, temps)
			}
		}
	}
	if err := attach(strings.NewReader("a")); err != nil {
		t.Fatalf("with space again: %v", err)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
