package artifacts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Files attached to a version are binaries such as photos and PDFs. Their bytes
// live on disk by SHA-256; this store keeps the immutable file list of every
// version and commits it with the version. Callers must have the bytes durably
// in place, and protected from the attachment sweep, before calling ApplyFiles.

// MaxAttachedFileBytes caps one attached file.
const MaxAttachedFileBytes int64 = 32 << 20

// maxAttachedHistoryBytes caps all files of one artifact, in every version and
// with the photos of its data, unless the store says otherwise.
const maxAttachedHistoryBytes int64 = 1 << 30

// ErrAttachedFileQuota refuses files that exceed a per-file, per-version or
// per-artifact limit. Existing versions stay as they are.
var ErrAttachedFileQuota = errors.New("artifact file limit exceeded; existing versions retained")

// The limits an AttachedFileLimitError names.
const (
	LimitFileBytes    = "file_bytes"
	LimitChangeBytes  = "change_bytes"
	LimitVersionFiles = "version_files"
	LimitVersionBytes = "version_bytes"
	LimitHistoryBytes = "history_bytes"
)

// AttachedFileLimitError says which limit a change exceeds. Used is what the
// artifact holds now and Needed what it would hold; both are in files for
// LimitVersionFiles and in bytes otherwise. Zero means not measured.
type AttachedFileLimitError struct {
	Limit                 string
	Used, Needed, Allowed int64
}

func (e *AttachedFileLimitError) Error() string {
	return fmt.Sprintf("%v: %s needs %d of %d", ErrAttachedFileQuota, e.Limit, e.Needed, e.Allowed)
}
func (e *AttachedFileLimitError) Unwrap() error { return ErrAttachedFileQuota }

// AttachedFile is one file of one version. The source fields say where it was
// copied from and are never serialized: only an owner or administrator may see
// them, so a caller has to release them on purpose.
type AttachedFile struct {
	Path         string `json:"path"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	MediaType    string `json:"media_type"`
	SourceCrewID string `json:"-"`
	SourcePath   string `json:"-"`
	// SourceUserID is the person who added the file, or for whom an agent did.
	SourceUserID string `json:"-"`
}

func (f AttachedFile) sameContent(o AttachedFile) bool {
	return f.SHA256 == o.SHA256 && f.MediaType == o.MediaType
}

// FilesRequest changes the attached files of the head and keeps its sources.
type FilesRequest struct {
	BaseVersion int64
	Add         []AttachedFile
	Remove      []string
	Message     string
	// Source also changes one source file of the base, in the same version.
	Source *SourceEdit
	// Record runs like VersionRequest.Record, for a new version only.
	Record func(ctx context.Context, tx *sql.Tx, r VersionReceipt) error
}

// SourceEdit is the new content of a source file that the base version has.
type SourceEdit struct {
	Path    string
	Content []byte
}

type FilesReceipt struct {
	Version int64  `json:"version"`
	Actor   string `json:"actor"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
	// Unchanged: the head already holds exactly this, no version was written.
	Unchanged bool `json:"unchanged"`
	// Replayed: this exact request already produced Version.
	Replayed bool `json:"replayed"`
}

func validVersionPath(name string) bool {
	return name != "" && len(name) <= 512 && !path.IsAbs(name) && path.Clean(name) == name &&
		name != "." && name != ".." && !strings.HasPrefix(name, "../") && !strings.ContainsAny(name, "\\\x00?#")
}

// checkAttachedPath refuses a path an attached file may not have. Control and
// text-direction characters can make a name read differently from what it is,
// its extension included. Saved sources keep the rule they always had.
func checkAttachedPath(name string) error {
	if !validVersionPath(name) {
		return fmt.Errorf("%w: unsafe file path %q", ErrVersionInvalid, name)
	}
	for _, r := range name {
		if unicode.IsControl(r) || isTextDirection(r) {
			return fmt.Errorf("%w: the file name %q contains a control or text-direction character; rename the file", ErrVersionInvalid, name)
		}
	}
	return nil
}

// ValidAttachedPath reports whether name can be the path of an attached file.
func ValidAttachedPath(name string) bool { return checkAttachedPath(name) == nil }

func isTextDirection(r rune) bool {
	return r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069 || r == 0x200E || r == 0x200F || r == 0x061C
}

func validVersionMediaType(mediaType string) bool {
	return len(mediaType) <= 255 && !strings.ContainsAny(mediaType, "\r\n")
}

func validSHA256(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// checkPathCollisions refuses a source and an attached file at one path, and a
// path that is a directory of another.
func checkPathCollisions(sources map[string]storedFile, files map[string]AttachedFile) error {
	if len(files) == 0 {
		return nil
	}
	taken := func(name string) bool {
		_, source := sources[name]
		_, file := files[name]
		return source || file
	}
	check := func(name string) error {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if taken(dir) {
				return fmt.Errorf("%w: a file and a folder use the same path", ErrVersionInvalid)
			}
		}
		return nil
	}
	for name := range files {
		if _, ok := sources[name]; ok {
			return fmt.Errorf("%w: a source file and an attached file use the same path", ErrVersionInvalid)
		}
		if err := check(name); err != nil {
			return err
		}
	}
	for name := range sources {
		if err := check(name); err != nil {
			return err
		}
	}
	return nil
}

func checkSourcesAgainstFiles(ctx context.Context, tx *sql.Tx, k VersionKey, version int64, sources map[string]storedFile) error {
	files, err := versionFiles(ctx, tx, k, version)
	if err != nil {
		return err
	}
	return checkPathCollisions(sources, attachedByPath(files))
}

// carryVersionFiles gives version to the same attached files as from.
func carryVersionFiles(ctx context.Context, tx *sql.Tx, k VersionKey, from, version int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO artifact_version_files(workspace_id,page_id,version,path,sha256,media_type,source_crew_id,source_path,source_user_id)
		SELECT workspace_id,page_id,?,path,sha256,media_type,source_crew_id,source_path,source_user_id FROM artifact_version_files WHERE workspace_id=? AND page_id=? AND version=?`,
		version, k.WorkspaceID, k.PageID, from)
	return err
}

// VersionFilesTx lists the files attached to a saved version.
func VersionFilesTx(ctx context.Context, tx *sql.Tx, k VersionKey, version int64) ([]AttachedFile, error) {
	return versionFiles(ctx, tx, k, version)
}

func versionFiles(ctx context.Context, tx *sql.Tx, k VersionKey, version int64) ([]AttachedFile, error) {
	out := []AttachedFile{}
	rows, err := tx.QueryContext(ctx, `SELECT f.path,f.sha256,b.size_bytes,f.media_type,coalesce(f.source_crew_id,''),coalesce(f.source_path,''),coalesce(f.source_user_id,'')
		FROM artifact_version_files f JOIN artifact_file_blobs b ON b.workspace_id=f.workspace_id AND b.page_id=f.page_id AND b.sha256=f.sha256
		WHERE f.workspace_id=? AND f.page_id=? AND f.version=? ORDER BY f.path`, k.WorkspaceID, k.PageID, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f AttachedFile
		if err = rows.Scan(&f.Path, &f.SHA256, &f.Size, &f.MediaType, &f.SourceCrewID, &f.SourcePath, &f.SourceUserID); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func attachedByPath(files []AttachedFile) map[string]AttachedFile {
	out := make(map[string]AttachedFile, len(files))
	for _, f := range files {
		out[f.Path] = f
	}
	return out
}

func sameAttachedFiles(a, b map[string]AttachedFile) bool {
	if len(a) != len(b) {
		return false
	}
	for name, f := range a {
		if o, ok := b[name]; !ok || !f.sameContent(o) {
			return false
		}
	}
	return true
}

// change applies r to the files of its base version.
func (r FilesRequest) change(base []AttachedFile) (next map[string]AttachedFile, added, removed int, err error) {
	next = attachedByPath(base)
	seen := make(map[string]bool, len(r.Add)+len(r.Remove))
	for _, name := range r.Remove {
		if _, ok := next[name]; !ok || seen[name] {
			return nil, 0, 0, fmt.Errorf("%w: a file to remove is not in this version", ErrVersionInvalid)
		}
		seen[name] = true
		delete(next, name)
		removed++
	}
	for _, f := range r.Add {
		if err := checkAttachedPath(f.Path); err != nil {
			return nil, 0, 0, err
		}
		if f.MediaType == "" || !validVersionMediaType(f.MediaType) || !validSHA256(f.SHA256) || f.Size < 0 || seen[f.Path] {
			return nil, 0, 0, fmt.Errorf("%w: repeated file path, or an unsafe media type or digest", ErrVersionInvalid)
		}
		if f.Size > MaxAttachedFileBytes {
			return nil, 0, 0, &AttachedFileLimitError{Limit: LimitFileBytes, Needed: f.Size, Allowed: MaxAttachedFileBytes}
		}
		seen[f.Path] = true
		if old, ok := next[f.Path]; ok && old.sameContent(f) {
			continue
		}
		next[f.Path] = f
		added++
	}
	return next, added, removed, nil
}

// CheckFiles refuses early what ApplyFiles would refuse for its paths alone, so
// that no byte is copied for nothing. r.Add needs only paths. It decides
// nothing for ApplyFiles, which checks everything again.
func (s *VersionStore) CheckFiles(ctx context.Context, k VersionKey, r FilesRequest, a VersionAuthorize) error {
	seen := make(map[string]bool, len(r.Add)+len(r.Remove))
	probe := FilesRequest{Remove: r.Remove}
	for _, name := range r.Remove {
		seen[name] = true
	}
	for _, f := range r.Add {
		if err := checkAttachedPath(f.Path); err != nil {
			return err
		}
		if seen[f.Path] {
			return fmt.Errorf("%w: repeated file path", ErrVersionInvalid)
		}
		seen[f.Path] = true
		probe.Add = append(probe.Add, AttachedFile{Path: f.Path, SHA256: strings.Repeat("0", 64), MediaType: "application/octet-stream"})
	}
	return s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error {
		latest, _, err := versionHead(ctx, tx, k)
		if err != nil {
			return err
		}
		if latest == 0 {
			return ErrVersionNotFound
		}
		if latest == r.BaseVersion+1 {
			// Perhaps a repeat, which only the copied bytes can prove.
			return nil
		}
		if latest != r.BaseVersion {
			return ErrVersionConflict
		}
		base, err := versionFiles(ctx, tx, k, latest)
		if err != nil {
			return err
		}
		next, _, _, err := probe.change(base)
		if err != nil {
			return err
		}
		if len(next) > s.opts.MaxAttachedFiles {
			return &AttachedFileLimitError{Limit: LimitVersionFiles, Used: int64(len(base)), Needed: int64(len(next)), Allowed: int64(s.opts.MaxAttachedFiles)}
		}
		m, err := readStoredManifest(ctx, tx, k, latest)
		if err != nil {
			return err
		}
		return checkPathCollisions(m.Files, next)
	})
}

// ApplyFiles appends a version with the head's sources and changed attached
// files. All changes land together or none do. Repeating a request whose
// response was lost returns the version it made; one that changes nothing
// writes nothing.
func (s *VersionStore) ApplyFiles(ctx context.Context, k VersionKey, r FilesRequest, a VersionAuthorize) (out FilesReceipt, err error) {
	if len(r.Add)+len(r.Remove) == 0 || len(r.Message) > 4096 {
		return FilesReceipt{}, ErrVersionInvalid
	}
	err = s.writeTransaction(ctx, k, a, func(tx *sql.Tx, actor string) error {
		latest, _, e := versionHead(ctx, tx, k)
		if e != nil {
			return e
		}
		if latest == 0 {
			return ErrVersionNotFound
		}
		if r.BaseVersion != latest {
			out, e = replayedFiles(ctx, tx, k, r, actor, latest)
			return e
		}
		base, e := versionFiles(ctx, tx, k, latest)
		if e != nil {
			return e
		}
		next, added, removed, e := r.change(base)
		if e != nil {
			return e
		}
		out = FilesReceipt{Version: latest, Actor: actor, Added: added, Removed: removed}
		if added+removed == 0 {
			out.Unchanged = true
			return nil
		}
		out.Version = latest + 1
		return s.appendFilesVersion(ctx, tx, k, r, actor, latest, next)
	})
	if err != nil {
		return FilesReceipt{}, err
	}
	if !out.Unchanged && !out.Replayed {
		s.published(ctx, k, VersionReceipt{out.Version, out.Actor})
	}
	return out, nil
}

// ErrVersionNotShared: the latest version is not the shared one.
var ErrVersionNotShared = errors.New("artifact has a later version that is not shared")

// ReplaceSharedFilesTx puts files in the place of those at the same paths and
// shares the version this makes. base has to be both shared and the latest: a
// later one is somebody's unshared work, which must neither be shared with it
// nor left behind. Earlier versions keep their files. The transaction holds the
// writer fence and has checked the right of actor to change and share.
func (s *VersionStore) ReplaceSharedFilesTx(ctx context.Context, tx *sql.Tx, k VersionKey, base int64, files []AttachedFile, message, actor string) (int64, error) {
	latest, shared, err := versionHead(ctx, tx, k)
	if err != nil {
		return 0, err
	}
	if base < 1 || shared != base {
		return 0, ErrVersionConflict
	}
	if latest != shared {
		return 0, ErrVersionNotShared
	}
	if err = CheckStorageHeadroom(ctx, tx, 32<<20); err != nil {
		return 0, err
	}
	old, err := versionFiles(ctx, tx, k, base)
	if err != nil {
		return 0, err
	}
	r := FilesRequest{BaseVersion: base, Add: files, Message: message}
	next, changed, _, err := r.change(old)
	if err != nil {
		return 0, err
	}
	if changed == 0 || len(next) != len(old) {
		return 0, fmt.Errorf("%w: nothing to replace", ErrVersionInvalid)
	}
	if err = s.appendFilesVersion(ctx, tx, k, r, actor, latest, next); err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE artifact_version_heads SET shared_version=? WHERE workspace_id=? AND page_id=?`, latest+1, k.WorkspaceID, k.PageID)
	return latest + 1, err
}

func (s *VersionStore) appendFilesVersion(ctx context.Context, tx *sql.Tx, k VersionKey, r FilesRequest, actor string, latest int64, next map[string]AttachedFile) error {
	if err := s.checkAttachedLimits(ctx, tx, k, latest, next); err != nil {
		return err
	}
	m, err := readStoredManifest(ctx, tx, k, latest)
	if err != nil {
		return err
	}
	if err = checkPathCollisions(m.Files, next); err != nil {
		return err
	}
	manifest, err := r.manifest(m)
	if err != nil {
		return err
	}
	q, err := s.quota(ctx, tx, k)
	if err != nil {
		return err
	}
	additional := int64(len(manifest.String))
	if r.Source != nil {
		additional += int64(len(r.Source.Content))
	}
	if q.UsedBytes+additional >= s.opts.MaxHistoryBytes {
		return ErrVersionQuota
	}
	if r.Source != nil {
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO artifact_version_blobs(workspace_id,page_id,hash,content) VALUES(?,?,?,?)`, k.WorkspaceID, k.PageID, r.Source.hash(), r.Source.Content); err != nil {
			return err
		}
	}
	version := latest + 1
	if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,message,actor,created_at,restored_from)
		SELECT workspace_id,page_id,?,coalesce(?,manifest_json),?,?,?,0 FROM artifact_versions WHERE workspace_id=? AND page_id=? AND version=?`,
		version, manifest, r.Message, actor, tsformat.Format(time.Now()), k.WorkspaceID, k.PageID, latest); err != nil {
		return err
	}
	if err = insertVersionFiles(ctx, tx, k, version, next); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE artifact_version_heads SET latest_version=? WHERE workspace_id=? AND page_id=?`, version, k.WorkspaceID, k.PageID); err != nil {
		return err
	}
	if r.Record != nil {
		return r.Record(ctx, tx, VersionReceipt{version, actor})
	}
	return nil
}

func (e *SourceEdit) hash() string {
	sum := sha256.Sum256(e.Content)
	return hex.EncodeToString(sum[:])
}

// manifest is what the new version stores instead of the manifest of its base;
// NULL without a change of a source.
func (r FilesRequest) manifest(base storedManifest) (sql.NullString, error) {
	if r.Source == nil {
		return sql.NullString{}, nil
	}
	file, ok := base.Files[r.Source.Path]
	if !ok {
		return sql.NullString{}, fmt.Errorf("%w: the source file to change is not in this version", ErrVersionInvalid)
	}
	files := maps.Clone(base.Files)
	files[r.Source.Path] = storedFile{r.Source.hash(), file.MediaType}
	raw, err := json.Marshal(storedManifest{base.EntryPoint, files})
	return sql.NullString{String: string(raw), Valid: true}, err
}

func insertVersionFiles(ctx context.Context, tx *sql.Tx, k VersionKey, version int64, files map[string]AttachedFile) error {
	for _, f := range files {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,?,?,?)`, k.WorkspaceID, k.PageID, f.SHA256, f.Size); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_version_files(workspace_id,page_id,version,path,sha256,media_type,source_crew_id,source_path,source_user_id) VALUES(?,?,?,?,?,?,nullif(?,''),nullif(?,''),nullif(?,''))`,
			k.WorkspaceID, k.PageID, version, f.Path, f.SHA256, f.MediaType, f.SourceCrewID, f.SourcePath, f.SourceUserID); err != nil {
			return err
		}
	}
	return nil
}

// firstFiles checks the attached files of a first version like a change of
// them. None is the ordinary case, and any later version refuses them.
func (s *VersionStore) firstFiles(ctx context.Context, tx *sql.Tx, k VersionKey, latest int64, add []AttachedFile, sources map[string]storedFile) (map[string]AttachedFile, error) {
	if len(add) == 0 {
		return nil, nil
	}
	if latest != 0 {
		return nil, fmt.Errorf("%w: only a first version starts with attached files", ErrVersionInvalid)
	}
	files, _, _, err := FilesRequest{Add: add}.change(nil)
	if err != nil {
		return nil, err
	}
	if err = checkPathCollisions(sources, files); err != nil {
		return nil, err
	}
	return files, s.checkAttachedLimits(ctx, tx, k, 0, files)
}

func (s *VersionStore) checkAttachedLimits(ctx context.Context, tx *sql.Tx, k VersionKey, latest int64, next map[string]AttachedFile) error {
	base, err := versionFiles(ctx, tx, k, latest)
	if err != nil {
		return err
	}
	if len(next) > s.opts.MaxAttachedFiles {
		return &AttachedFileLimitError{Limit: LimitVersionFiles, Used: int64(len(base)), Needed: int64(len(next)), Allowed: int64(s.opts.MaxAttachedFiles)}
	}
	var used int64
	for _, f := range base {
		used += f.Size
	}
	stored := map[string]bool{}
	var history, total int64
	rows, err := tx.QueryContext(ctx, `SELECT sha256,size_bytes FROM artifact_file_blobs WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sha string
		var size int64
		if err = rows.Scan(&sha, &size); err != nil {
			return err
		}
		stored[sha] = true
		history += size
	}
	if err = rows.Err(); err != nil {
		return err
	}
	usedHistory := history
	for _, f := range next {
		total += f.Size
		if !stored[f.SHA256] {
			stored[f.SHA256] = true
			history += f.Size
		}
	}
	if total > s.opts.MaxAttachedVersionBytes {
		return &AttachedFileLimitError{Limit: LimitVersionBytes, Used: used, Needed: total, Allowed: s.opts.MaxAttachedVersionBytes}
	}
	if history > s.opts.MaxAttachedHistoryBytes {
		return &AttachedFileLimitError{Limit: LimitHistoryBytes, Used: usedHistory, Needed: history, Allowed: s.opts.MaxAttachedHistoryBytes}
	}
	return nil
}

// replayedFiles recognizes a repeat of the request that made the head: same
// actor, base, message and result. Anything else is an ordinary conflict.
func replayedFiles(ctx context.Context, tx *sql.Tx, k VersionKey, r FilesRequest, actor string, latest int64) (FilesReceipt, error) {
	if r.BaseVersion < 1 || latest != r.BaseVersion+1 {
		return FilesReceipt{}, ErrVersionConflict
	}
	stored, err := readStoredManifest(ctx, tx, k, r.BaseVersion)
	if err != nil {
		return FilesReceipt{}, err
	}
	manifest, err := r.manifest(stored)
	if err != nil {
		return FilesReceipt{}, ErrVersionConflict
	}
	var same int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_versions h JOIN artifact_versions b ON b.workspace_id=h.workspace_id AND b.page_id=h.page_id AND b.version=?
		WHERE h.workspace_id=? AND h.page_id=? AND h.version=? AND h.actor=? AND h.message=? AND h.restored_from=0 AND h.manifest_json=coalesce(?,b.manifest_json)`,
		r.BaseVersion, k.WorkspaceID, k.PageID, latest, actor, r.Message, manifest).Scan(&same); err != nil {
		return FilesReceipt{}, err
	}
	if same != 1 {
		return FilesReceipt{}, ErrVersionConflict
	}
	base, err := versionFiles(ctx, tx, k, r.BaseVersion)
	if err != nil {
		return FilesReceipt{}, err
	}
	head, err := versionFiles(ctx, tx, k, latest)
	if err != nil {
		return FilesReceipt{}, err
	}
	next, added, removed, err := r.change(base)
	if err != nil || added+removed == 0 || !sameAttachedFiles(next, attachedByPath(head)) {
		return FilesReceipt{}, ErrVersionConflict
	}
	return FilesReceipt{Version: latest, Actor: actor, Added: added, Removed: removed, Replayed: true}, nil
}

// FilesDiff compares a version's attached files with an earlier version.
type FilesDiff struct {
	Since   int64    `json:"since"`
	Added   []string `json:"added"`
	Changed []string `json:"changed"`
	Removed []string `json:"removed"`
}

type FilesView struct {
	Version int64
	Files   []AttachedFile
	Diff    *FilesDiff
}

// ViewFiles lists the attached files of the version the authority selects. A
// diff (since > 0) names another version, so it needs full history authority.
func (s *VersionStore) ViewFiles(ctx context.Context, k VersionKey, since int64, a VersionViewAuthorize) (out FilesView, err error) {
	err = s.viewSelected(ctx, k, a, func(tx *sql.Tx, selection VersionSelection, version int64) error {
		var e error
		out.Version = version
		if out.Files, e = versionFiles(ctx, tx, k, version); e != nil || since == 0 {
			return e
		}
		if since < 0 {
			return ErrVersionInvalid
		}
		if selection.SharedOnly || !selection.IncludeHistory {
			return ErrVersionNotFound
		}
		if e = versionExists(ctx, tx, k, since); e != nil {
			return e
		}
		old, e := versionFiles(ctx, tx, k, since)
		if e != nil {
			return e
		}
		out.Diff = diffFiles(since, old, out.Files)
		return nil
	})
	if err != nil {
		return FilesView{}, err
	}
	return out, nil
}

func diffFiles(since int64, old, files []AttachedFile) *FilesDiff {
	d := &FilesDiff{Since: since, Added: []string{}, Changed: []string{}, Removed: []string{}}
	before, now := attachedByPath(old), attachedByPath(files)
	for _, f := range files {
		if o, ok := before[f.Path]; !ok {
			d.Added = append(d.Added, f.Path)
		} else if !o.sameContent(f) {
			d.Changed = append(d.Changed, f.Path)
		}
	}
	for _, f := range old {
		if _, ok := now[f.Path]; !ok {
			d.Removed = append(d.Removed, f.Path)
		}
	}
	return d
}

// ViewFile finds one file by digest, only within the version the authority
// selects. A digest elsewhere in the workspace is reported as not found.
// When several paths hold the same bytes, one with a known type wins, so an
// image is displayed whatever else its bytes are called. It also returns that
// version's number.
func (s *VersionStore) ViewFile(ctx context.Context, k VersionKey, sha string, a VersionViewAuthorize) (out AttachedFile, version int64, err error) {
	if !validSHA256(sha) {
		return AttachedFile{}, 0, ErrVersionNotFound
	}
	err = s.viewSelected(ctx, k, a, func(tx *sql.Tx, _ VersionSelection, selected int64) error {
		version = selected
		files, e := versionFiles(ctx, tx, k, version)
		if e != nil {
			return e
		}
		found := false
		for _, f := range files {
			if f.SHA256 == sha && (!found || out.MediaType == "application/octet-stream") {
				out, found = f, true
			}
		}
		if !found {
			return ErrVersionNotFound
		}
		return nil
	})
	if err != nil {
		return AttachedFile{}, 0, err
	}
	return out, version, nil
}

// viewSelected resolves the authority's selection to an existing version, by
// the rules of View.
func (s *VersionStore) viewSelected(ctx context.Context, k VersionKey, a VersionViewAuthorize, fn func(*sql.Tx, VersionSelection, int64) error) error {
	if a == nil {
		return fmt.Errorf("%w: view authority required", ErrVersionInvalid)
	}
	var selection VersionSelection
	transaction := s.transaction
	if s.snapshot {
		transaction = s.snapshotTransaction
	}
	return transaction(ctx, k, stableSelection(a, &selection), func(tx *sql.Tx, _ string) error {
		latest, shared, err := versionHead(ctx, tx, k)
		if err != nil {
			return err
		}
		version := selection.Version
		switch {
		case version < 0:
			return ErrVersionInvalid
		case latest == 0, selection.SharedOnly && (shared == 0 || version != 0 && version != shared):
			return ErrVersionNotFound
		case selection.SharedOnly:
			version = shared
		case version == 0:
			version = latest
		}
		if err = versionExists(ctx, tx, k, version); err != nil {
			return err
		}
		return fn(tx, selection, version)
	})
}

func versionExists(ctx context.Context, tx *sql.Tx, k VersionKey, version int64) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_versions WHERE workspace_id=? AND page_id=? AND version=?`, k.WorkspaceID, k.PageID, version).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return ErrVersionNotFound
	}
	return nil
}
