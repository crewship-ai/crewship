package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/glb"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/safepath"
)

// maxArtifactFilesImportBytes caps the bytes one request may attach.
const maxArtifactFilesImportBytes int64 = 64 << 20

// artifactFilesDiskReserve must stay free on the storage volume after an
// import. The database headroom check probes only the database's volume.
const artifactFilesDiskReserve uint64 = 1 << 30

var errArtifactFilesDisk = errors.New("not enough free space on the storage volume")

// artifactFilesDiskUsage is a test seam.
var artifactFilesDiskUsage = diskusage.Usage

// artifactFilesDiskError turns any sign of a full volume or an exhausted disk
// quota into the one refusal that names it.
func artifactFilesDiskError(err error) error {
	const sqliteFull = 13 // SQLITE_FULL: the database's own volume is full.
	var database *sqlite.Error
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || errors.As(err, &database) && database.Code()&0xff == sqliteFull {
		return errArtifactFilesDisk
	}
	return err
}

// Test seams for a disk that fills up at one step.
var (
	artifactFilesMkdirAll   = os.MkdirAll
	artifactFilesCreateTemp = os.CreateTemp
	artifactFilesRename     = os.Rename
)

// artifactFileStage copies files for one import. Each is hashed while it is
// copied, so the recorded digest describes the stored bytes whatever happens
// to the source. Staged copies are .tmp- files: no reader resolves them, and
// the attachment sweep removes them only once they are old.
type artifactFileStage struct {
	db                *sql.DB
	logger            *slog.Logger
	root, workspaceID string
	files             []artifacts.AttachedFile
	temps             []string
	total             int64
}

func newArtifactFileStage(db *sql.DB, logger *slog.Logger, root, workspaceID string) (*artifactFileStage, error) {
	if root == "" {
		return nil, errors.New("file storage is not configured")
	}
	if _, err := safepath.ValidateComponent(workspaceID); err != nil {
		return nil, fmt.Errorf("workspace id is not a safe path component: %w", err)
	}
	s := &artifactFileStage{db: db, logger: logger, root: root, workspaceID: workspaceID}
	if err := artifactFilesMkdirAll(s.dir(), 0o750); err != nil {
		return nil, artifactFilesDiskError(fmt.Errorf("create attachment dir: %w", err))
	}
	usage, err := artifactFilesDiskUsage(root)
	if err != nil {
		return nil, fmt.Errorf("probe storage volume: %w", err)
	}
	if usage.FreeBytes < artifactFilesDiskReserve+uint64(maxArtifactFilesImportBytes) {
		return nil, errArtifactFilesDisk
	}
	return s, nil
}

func (s *artifactFileStage) dir() string {
	return filepath.Join(s.root, "attachments", s.workspaceID)
}

// add stages one file and fills in its digest and size.
func (s *artifactFileStage) add(ctx context.Context, file artifacts.AttachedFile, r io.Reader) (err error) {
	limit := min(artifacts.MaxAttachedFileBytes, maxArtifactFilesImportBytes-s.total)
	defer func() { err = artifactFilesDiskError(err) }()
	tmp, err := artifactFilesCreateTemp(s.dir(), ".tmp-*")
	if err != nil {
		return fmt.Errorf("create artifact file temp: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(contextReader{ctx, r}, limit+1))
	if err != nil {
		return fmt.Errorf("copy artifact file: %w", err)
	}
	if n > limit {
		exceeded := &artifacts.AttachedFileLimitError{Limit: artifacts.LimitFileBytes, Allowed: artifacts.MaxAttachedFileBytes}
		if limit < artifacts.MaxAttachedFileBytes {
			exceeded = &artifacts.AttachedFileLimitError{Limit: artifacts.LimitChangeBytes, Allowed: maxArtifactFilesImportBytes}
		}
		return exceeded
	}
	if err = tmp.Chmod(0o640); err != nil {
		return fmt.Errorf("chmod artifact file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync artifact file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close artifact file: %w", err)
	}
	file.SHA256, file.Size = hex.EncodeToString(hash.Sum(nil)), n
	s.files, s.temps = append(s.files, file), append(s.temps, tmp.Name())
	s.total += n
	return nil
}

// checkModel checks the file staged last as a 3D model and records its type.
func (s *artifactFileStage) checkModel() error {
	last := len(s.files) - 1
	f, err := os.Open(s.temps[last])
	if err != nil {
		return artifactFilesDiskError(fmt.Errorf("open staged model: %w", err))
	}
	defer f.Close()
	if err = glb.Check(f, s.files[last].Size); err != nil {
		return err
	}
	s.files[last].MediaType = glb.MediaType
	return nil
}

// discard removes staged copies that were not published. Always defer it.
func (s *artifactFileStage) discard() {
	for _, name := range s.temps {
		_ = os.Remove(name)
	}
}

// publish moves the staged files to their content addresses and runs commit,
// which must insert the rows naming them. The blob locks are held across both,
// so the sweep never sees a published file without its row. When commit fails,
// files that nothing else names are removed again.
func (s *artifactFileStage) publish(ctx context.Context, commit func([]artifacts.AttachedFile) error) error {
	digests := make([]string, len(s.files))
	for i, f := range s.files {
		digests[i] = f.SHA256
	}
	unlock := lockAttachmentBlobs(s.workspaceID, digests)
	err := s.place()
	if err == nil {
		err = commit(s.files)
	}
	unlock()
	if err != nil {
		reclaimAttachmentDigests(context.WithoutCancel(ctx), s.db, s.logger, s.root, s.workspaceID, digests)
	}
	return err
}

// place renames every staged file into the content-addressed tree and makes
// the names durable. Replacing an existing blob is harmless: its name says the
// bytes are the same, and the rename is atomic.
func (s *artifactFileStage) place() (err error) {
	defer func() { err = artifactFilesDiskError(err) }()
	// Up to the storage root, whose own entry for attachments is new on a
	// fresh server.
	dirs := []string{s.dir(), filepath.Dir(s.dir()), s.root}
	for i, f := range s.files {
		dst, err := attachmentBlobPath(s.root, s.workspaceID, f.SHA256)
		if err != nil {
			return err
		}
		if err = artifactFilesMkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return fmt.Errorf("create attachment dir: %w", err)
		}
		if err = artifactFilesRename(s.temps[i], dst); err != nil {
			return fmt.Errorf("commit artifact file: %w", err)
		}
		if dir := filepath.Dir(dst); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		if err := syncDir(dir); err != nil {
			return fmt.Errorf("sync attachment dir: %w", err)
		}
	}
	return nil
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// lockAttachmentBlobs is lockAttachmentBlob for several digests. Stripes are
// taken once each and in ascending order, so two callers cannot deadlock.
func lockAttachmentBlobs(workspaceID string, digests []string) (unlock func()) {
	stripes := make([]uint32, 0, len(digests))
	for _, sha := range digests {
		stripes = append(stripes, attachmentBlobStripe(workspaceID, sha))
	}
	slices.Sort(stripes)
	stripes = slices.Compact(stripes)
	for _, i := range stripes {
		attachmentBlobLocks[i].Lock()
	}
	return func() {
		for _, i := range stripes {
			attachmentBlobLocks[i].Unlock()
		}
	}
}

// contextReader stops a long copy when its request ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
