package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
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
		select {
		case <-swept:
			return errors.New("the sweep ran between the file and its row")
		case <-time.After(200 * time.Millisecond):
		}
		return commit(1)(files)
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
	if err := s.add(t.Context(), file, zeros(artifacts.MaxAttachedFileBytes+1)); !errors.Is(err, errArtifactFilesTooLarge) {
		t.Fatalf("oversized file: %v", err)
	}
	for range 2 {
		if err := s.add(t.Context(), file, zeros(artifacts.MaxAttachedFileBytes)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.add(t.Context(), file, zeros(1)); !errors.Is(err, errArtifactFilesTooLarge) {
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

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }
