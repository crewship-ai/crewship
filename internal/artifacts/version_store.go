package artifacts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
	"slices"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

var (
	ErrVersionAuthority   = errors.New("artifact authority changed before publication")
	ErrVersionDurability  = errors.New("artifact versions require FULL synchronous durability")
	ErrVersionContentType = errors.New("artifact content family does not match installed version store")
	ErrVersionNotFound    = errors.New("artifact version not found")
	ErrVersionConflict    = errors.New("artifact base_version conflict; reload current version before publishing")
	ErrVersionQuota       = errors.New("artifact history quota exceeded; existing history retained")
	ErrVersionInvalid     = errors.New("invalid artifact manifest")
)

type VersionKey struct{ WorkspaceID, PageID string }

// VersionAuthorize must check current authority, and any lease/mandate, in the
// supplied transaction. It is called before work and again immediately before
// commit, and must return the same actor. Initialization/audit side effects must
// be idempotent within this transaction. The returned actor is the sole persisted
// audit identity.
type VersionAuthorize func(context.Context, *sql.Tx) (string, error)
type VersionOptions struct {
	// ContentType is host configuration. It is pinned on first publication.
	ContentType                      string
	Enabled                          bool
	MaxHistoryBytes, MaxVersionBytes int64
	MaxWorkspaceHistoryBytes         int64
	MaxFiles                         int
	WarningPercent                   int
	// Limits for files attached to a version (version_files.go). They are
	// separate from the source limits above.
	MaxAttachedFiles                                 int
	MaxAttachedVersionBytes, MaxAttachedHistoryBytes int64
	// Published, when set, runs after a transaction that appended a version
	// has committed (Apply, ApplyChanged, Restore). It never runs for a
	// refused, rolled back or unchanged request. It must not block: it runs
	// on the saving request.
	Published func(ctx context.Context, k VersionKey, r VersionReceipt)
}
type VersionFile struct {
	Content   []byte `json:"content"`
	MediaType string `json:"media_type"`
}
type VersionRequest struct {
	BaseVersion int64                  `json:"base_version"`
	EntryPoint  string                 `json:"entry_point"`
	Files       map[string]VersionFile `json:"files"`
	Message     string                 `json:"message,omitempty"`
	// Attached are the files a first version starts with. Later versions keep
	// theirs and change them through ApplyFiles.
	Attached []AttachedFile `json:"-"`

	// Record, when set, runs on the saving transaction after the new version is
	// inserted and before the commit, with that version's receipt. Its error
	// rolls the version back, so what it writes (an audit row) commits with the
	// version or not at all. A request that writes no version (a conflict, an
	// ApplyChanged repeat, a refusal) never calls it.
	Record func(ctx context.Context, tx *sql.Tx, r VersionReceipt) error `json:"-"`
	// RecordUnchanged records an operation's receipt in the same transaction
	// when ApplyChanged confirms that its files are already the current head.
	RecordUnchanged func(ctx context.Context, tx *sql.Tx, r VersionReceipt) error `json:"-"`
}
type VersionReceipt struct {
	Version int64  `json:"version"`
	Actor   string `json:"actor"`
}
type VersionManifest struct {
	Version      int64                  `json:"version"`
	EntryPoint   string                 `json:"entry_point"`
	Files        map[string]VersionFile `json:"files"`
	Message      string                 `json:"message,omitempty"`
	Actor        string                 `json:"actor"`
	CreatedAt    string                 `json:"created_at"`
	RestoredFrom int64                  `json:"restored_from,omitempty"`
}
type VersionInfo struct {
	Version      int64  `json:"version"`
	EntryPoint   string `json:"entry_point"`
	Message      string `json:"message,omitempty"`
	Actor        string `json:"actor"`
	CreatedAt    string `json:"created_at"`
	RestoredFrom int64  `json:"restored_from,omitempty"`
	// EntryHash and EntrySize describe the entry point file (hex SHA-256, bytes); listings fill
	// them from the manifest and the blob's stored length, never by reading the content.
	EntryHash string `json:"-"`
	EntrySize int64  `json:"-"`
}
type VersionQuota struct {
	UsedBytes  int64  `json:"used_bytes"`
	LimitBytes int64  `json:"limit_bytes"`
	Warning    bool   `json:"warning"`
	Retention  string `json:"retention"`

	// Level is none, near, critical or full (see quotaLevel); omitted when the
	// quota is withheld. Warning stays true from near upwards for older clients.
	Level string `json:"level,omitempty"`

	// StorageLevel is the coarse aggregate (workspace and instance) capacity
	// level. It never carries byte counts of other Pages; owners read those
	// through the workspace storage endpoint. Omitted when withheld.
	StorageLevel string                `json:"storage_level,omitempty"`
	Storage      AggregateStorageQuota `json:"-"`
}
type VersionState struct {
	LatestVersion int64           `json:"latest_version"`
	SharedVersion int64           `json:"shared_version"`
	Manifest      VersionManifest `json:"manifest"`
	Quota         VersionQuota    `json:"quota"`
}
type VersionStore struct {
	db   *sql.DB
	opts VersionOptions
	// snapshot: see SnapshotReads.
	snapshot bool
}

// SnapshotReads returns the store with ViewFiles and ViewFile reading one
// database snapshot instead of taking the writer fence, so a page full of
// photos neither waits for writers nor delays them. The authority is decided
// in the same snapshot as the file list, and what a version contains never
// changes. A revocation that commits meanwhile applies from the next read.
// The authority must not write: a run's authority does, so runs keep the fence.
func (s *VersionStore) SnapshotReads() *VersionStore {
	out := *s
	out.snapshot = true
	return &out
}

func NewVersionStore(db *sql.DB, opts VersionOptions) *VersionStore {
	if opts.ContentType == "" {
		opts.ContentType = "artifact_project"
	}
	if opts.MaxHistoryBytes <= 0 {
		opts.MaxHistoryBytes = 256 << 20
	}
	if opts.MaxVersionBytes <= 0 {
		opts.MaxVersionBytes = 32 << 20
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = 256
	}
	if opts.WarningPercent <= 0 || opts.WarningPercent > 100 {
		opts.WarningPercent = 80
	}
	if opts.MaxAttachedFiles <= 0 {
		opts.MaxAttachedFiles = 256
	}
	if opts.MaxAttachedVersionBytes <= 0 {
		opts.MaxAttachedVersionBytes = 256 << 20
	}
	if opts.MaxAttachedHistoryBytes <= 0 {
		opts.MaxAttachedHistoryBytes = maxAttachedHistoryBytes
	}
	return &VersionStore{db: db, opts: opts}
}
func (s *VersionStore) transaction(ctx context.Context, k VersionKey, a VersionAuthorize, fn func(*sql.Tx, string) error) error {
	return s.transactionScope(ctx, k, a, fn, false, false)
}
func (s *VersionStore) writeTransaction(ctx context.Context, k VersionKey, a VersionAuthorize, fn func(*sql.Tx, string) error) error {
	return s.transactionScope(ctx, k, a, fn, false, true)
}
func (s *VersionStore) transactionScope(ctx context.Context, k VersionKey, a VersionAuthorize, fn func(*sql.Tx, string) error, allowNewPage, consume bool) (result error) {
	defer func() { result = StorageBudgetError(result) }()
	if err := s.admit(k, a, allowNewPage); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, s.db, tx)()
	var synchronous int
	if err = tx.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return err
	}
	if synchronous < 2 {
		return ErrVersionDurability
	}
	// Establish the existing database writer fence before checking live authority.
	if _, err = tx.ExecContext(ctx, `UPDATE document_writer_fence SET seq=seq WHERE id=1`); err != nil {
		return err
	}
	if s.opts.MaxWorkspaceHistoryBytes > 0 {
		if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_storage_workspaces(workspace_id,max_bytes) VALUES(?,?) ON CONFLICT(workspace_id) DO UPDATE SET max_bytes=excluded.max_bytes`, k.WorkspaceID, s.opts.MaxWorkspaceHistoryBytes); err != nil {
			return err
		}
	}
	actor, err := a(ctx, tx)
	if err != nil {
		return err
	}
	if actor == "" {
		return fmt.Errorf("%w: empty actor", ErrVersionInvalid)
	}
	if err = s.checkPage(ctx, tx, k); err != nil {
		return err
	}

	if consume {
		if err = ConsumeStorageUpload(ctx, tx, k); err != nil {
			return err
		}
		if err = CheckStorageHeadroom(ctx, tx, 32<<20); err != nil {
			return err
		}
	}
	if err = fn(tx, actor); err != nil {
		return StorageBudgetError(err)
	}
	finalActor, err := a(ctx, tx)
	if err != nil {
		return err
	}
	if finalActor != actor {
		return ErrVersionAuthority
	}
	return tx.Commit()
}

// admit checks what a call needs before any transaction.
func (s *VersionStore) admit(k VersionKey, a VersionAuthorize, allowNewPage bool) error {
	if s == nil || s.db == nil || !s.opts.Enabled {
		return ErrDisabled
	}
	switch {
	case s.opts.ContentType == "artifact_project", s.opts.ContentType == "design", craftapps.IsApplication(s.opts.ContentType):
	default:
		return fmt.Errorf("%w: unsupported content family", ErrVersionInvalid)
	}
	if k.WorkspaceID == "" || k.PageID == "" && !allowNewPage || a == nil {
		return fmt.Errorf("%w: page, workspace and authority required", ErrVersionInvalid)
	}
	return nil
}

// checkPage refuses a missing Page and one of another content family.
func (s *VersionStore) checkPage(ctx context.Context, tx *sql.Tx, k VersionKey) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pages WHERE id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&exists); err != nil {
		return err
	}
	if k.PageID != "" && exists != 1 {
		return ErrVersionNotFound
	}
	var installedType string
	err := tx.QueryRowContext(ctx, `SELECT content_type FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&installedType)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && installedType != s.opts.ContentType {
		return ErrVersionContentType
	}
	return nil
}

// snapshotTransaction is transaction for SnapshotReads: one deferred read
// transaction, with no writer fence and nothing written.
func (s *VersionStore) snapshotTransaction(ctx context.Context, k VersionKey, a VersionAuthorize, fn func(*sql.Tx, string) error) error {
	if err := s.admit(k, a, false); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, s.db, tx)()
	actor, err := a(ctx, tx)
	if err != nil {
		return err
	}
	if actor == "" {
		return fmt.Errorf("%w: empty actor", ErrVersionInvalid)
	}
	if err = s.checkPage(ctx, tx, k); err != nil {
		return err
	}
	return fn(tx, actor)
}
func versionHead(ctx context.Context, tx *sql.Tx, k VersionKey) (latest, shared int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&latest, &shared)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}
func (s *VersionStore) quota(ctx context.Context, tx *sql.Tx, k VersionKey) (q VersionQuota, err error) {
	q.LimitBytes = s.opts.MaxHistoryBytes
	q.Retention = "keep-all"
	// Native proposals have a separate retained budget. They cannot consume
	// the human's version allowance or make Read/View/Save scan candidates.
	err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT sum(length(content)) FROM artifact_version_blobs WHERE workspace_id=? AND page_id=?),0)+coalesce((SELECT sum(length(CAST(manifest_json AS BLOB))+length(CAST(message AS BLOB))+length(CAST(actor AS BLOB))+length(created_at)+128) FROM artifact_versions WHERE workspace_id=? AND page_id=?),0)`, k.WorkspaceID, k.PageID, k.WorkspaceID, k.PageID).Scan(&q.UsedBytes)
	if err == nil {
		q.Storage, err = storageQuota(ctx, tx, k.WorkspaceID)
	}
	q.StorageLevel = q.Storage.Level(s.opts.WarningPercent)
	q.Level = quotaLevel(q.UsedBytes, q.LimitBytes, s.opts.WarningPercent)
	q.Warning = q.Level != "" && q.Level != QuotaLevelNone || q.StorageLevel != "" && q.StorageLevel != QuotaLevelNone
	return
}
func (s *VersionStore) Read(ctx context.Context, k VersionKey, a VersionAuthorize) (out VersionState, err error) {
	err = s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error {
		var e error
		out.LatestVersion, out.SharedVersion, e = versionHead(ctx, tx, k)
		if e != nil {
			return e
		}
		if out.LatestVersion == 0 {
			return ErrVersionNotFound
		}
		out.Manifest, e = readVersion(ctx, tx, k, out.LatestVersion)
		if e != nil {
			return e
		}
		out.Quota, e = s.quota(ctx, tx, k)
		return e
	})
	if err != nil {
		return VersionState{}, err
	}
	return
}

// WithWriteFence runs metadata work under the same writer fence and
// before-and-after authority checks as a version publication.
func (s *VersionStore) WithWriteFence(ctx context.Context, k VersionKey, a VersionAuthorize, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error { return fn(tx) })
}

// ReadVersionFenced reads one version inside a transaction that holds the
// document writer fence, then runs after(tx, manifest, err) in that same
// transaction before it commits. ErrVersionNotFound is passed to after, not
// returned, so a caller can record what it proved absent atomically with the
// read; after's own error rolls the transaction back.
func (s *VersionStore) ReadVersionFenced(ctx context.Context, k VersionKey, version int64, a VersionAuthorize, after func(*sql.Tx, VersionManifest, error) error) error {
	return s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error {
		m, e := readVersion(ctx, tx, k, version)
		if e != nil && !errors.Is(e, ErrVersionNotFound) {
			return e
		}
		return after(tx, m, e)
	})
}
func (s *VersionStore) ReadVersion(ctx context.Context, k VersionKey, version int64, a VersionAuthorize) (out VersionManifest, err error) {
	err = s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error { var e error; out, e = readVersion(ctx, tx, k, version); return e })
	if err != nil {
		return VersionManifest{}, err
	}
	return
}

// ReadVersionWithHead reads one stored version and the current head in the
// same transaction, under the caller's live authority. It never writes: the
// head is reported so a caller can tell an old version from the current one.
func (s *VersionStore) ReadVersionWithHead(ctx context.Context, k VersionKey, version int64, a VersionAuthorize) (out VersionManifest, latest int64, err error) {
	if version < 1 {
		return VersionManifest{}, 0, fmt.Errorf("%w: version", ErrVersionInvalid)
	}
	err = s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error {
		var e error
		if latest, _, e = versionHead(ctx, tx, k); e != nil {
			return e
		}
		out, e = readVersion(ctx, tx, k, version)
		return e
	})
	if err != nil {
		return VersionManifest{}, 0, err
	}
	return
}

type storedFile struct {
	Hash      string `json:"hash"`
	MediaType string `json:"media_type"`
}
type storedManifest struct {
	EntryPoint string                `json:"entry_point"`
	Files      map[string]storedFile `json:"files"`
}

// readStoredManifest reads a version's source list without file contents.
func readStoredManifest(ctx context.Context, tx *sql.Tx, k VersionKey, version int64) (m storedManifest, err error) {
	var raw []byte
	if err = tx.QueryRowContext(ctx, `SELECT manifest_json FROM artifact_versions WHERE workspace_id=? AND page_id=? AND version=?`, k.WorkspaceID, k.PageID, version).Scan(&raw); err != nil {
		return storedManifest{}, err
	}
	err = json.Unmarshal(raw, &m)
	return m, err
}

// ReadVersionTx reads one version inside the caller's transaction. It checks no
// access: the caller has done so in the same transaction.
func ReadVersionTx(ctx context.Context, tx *sql.Tx, k VersionKey, version int64) (VersionManifest, error) {
	return readVersion(ctx, tx, k, version)
}

func readVersion(ctx context.Context, tx *sql.Tx, k VersionKey, version int64) (out VersionManifest, err error) {
	var raw []byte
	out.Version = version
	err = tx.QueryRowContext(ctx, `SELECT manifest_json,message,actor,created_at,restored_from FROM artifact_versions WHERE workspace_id=? AND page_id=? AND version=?`, k.WorkspaceID, k.PageID, version).Scan(&raw, &out.Message, &out.Actor, &out.CreatedAt, &out.RestoredFrom)
	if errors.Is(err, sql.ErrNoRows) {
		return VersionManifest{}, ErrVersionNotFound
	}
	if err != nil {
		return VersionManifest{}, err
	}
	var m storedManifest
	if err = json.Unmarshal(raw, &m); err != nil {
		return VersionManifest{}, err
	}
	out.EntryPoint = m.EntryPoint
	out.Files = make(map[string]VersionFile, len(m.Files))
	for name, f := range m.Files {
		var content []byte
		if err = tx.QueryRowContext(ctx, `SELECT content FROM artifact_version_blobs WHERE workspace_id=? AND page_id=? AND hash=?`, k.WorkspaceID, k.PageID, f.Hash).Scan(&content); err != nil {
			return VersionManifest{}, err
		}
		out.Files[name] = VersionFile{content, f.MediaType}
	}
	return
}
func (s *VersionStore) Apply(ctx context.Context, k VersionKey, r VersionRequest, a VersionAuthorize) (out VersionReceipt, err error) {
	err = s.writeTransaction(ctx, k, a, func(tx *sql.Tx, actor string) error {
		var e error
		out, e = s.publish(ctx, tx, k, r, actor, 0)
		return e
	})
	if err != nil {
		return VersionReceipt{}, err
	}
	s.published(ctx, k, out)
	return
}

// published reports a committed version to VersionOptions.Published.
func (s *VersionStore) published(ctx context.Context, k VersionKey, r VersionReceipt) {
	if s.opts.Published != nil {
		s.opts.Published(ctx, k, r)
	}
}

type versionTransactionTimingKey struct{}

// WithVersionTransactionTiming observes the duration of ApplyChanged's write transaction.
func WithVersionTransactionTiming(ctx context.Context, observe func(time.Duration)) context.Context {
	return context.WithValue(ctx, versionTransactionTimingKey{}, observe)
}

// ApplyChanged is Apply for a writer whose repeat must not grow history. When
// the base is the head and the head already holds exactly these files, it
// writes and charges nothing and reports unchanged with the head as the receipt
// version. The same authority and writer fence run first, so a caller that
// could not save learns nothing. Any other request is an ordinary Apply.
func (s *VersionStore) ApplyChanged(ctx context.Context, k VersionKey, r VersionRequest, a VersionAuthorize) (out VersionReceipt, unchanged bool, err error) {
	started := time.Now()
	err = s.writeTransaction(ctx, k, a, func(tx *sql.Tx, actor string) error {
		same, e := headHolds(ctx, tx, k, r)
		if e != nil {
			return e
		}
		if same {
			out, unchanged = VersionReceipt{r.BaseVersion, actor}, true
			if r.RecordUnchanged != nil {
				return r.RecordUnchanged(ctx, tx, out)
			}
			return nil
		}
		out, e = s.publish(ctx, tx, k, r, actor, 0)
		return e
	})
	if observe, ok := ctx.Value(versionTransactionTimingKey{}).(func(time.Duration)); ok {
		observe(time.Since(started))
	}
	if err != nil {
		return VersionReceipt{}, false, err
	}
	if !unchanged {
		s.published(ctx, k, out)
	}
	return
}

// headHolds compares file hashes and media types against the base when it is
// the head. An earlier version with the same content does not count.
func headHolds(ctx context.Context, tx *sql.Tx, k VersionKey, r VersionRequest) (bool, error) {
	latest, _, err := versionHead(ctx, tx, k)
	if err != nil || latest == 0 || latest != r.BaseVersion {
		return false, err
	}
	m, err := readStoredManifest(ctx, tx, k, latest)
	if err != nil {
		return false, err
	}
	if m.EntryPoint != r.EntryPoint || len(m.Files) != len(r.Files) {
		return false, nil
	}
	for name, file := range r.Files {
		stored, ok := m.Files[name]
		sum := sha256.Sum256(file.Content)
		if !ok || stored.MediaType != file.MediaType || stored.Hash != hex.EncodeToString(sum[:]) {
			return false, nil
		}
	}
	return true, nil
}
func (s *VersionStore) publish(ctx context.Context, tx *sql.Tx, k VersionKey, r VersionRequest, actor string, restored int64) (VersionReceipt, error) {
	latest, _, err := versionHead(ctx, tx, k)
	if err != nil {
		return VersionReceipt{}, err
	}
	if r.BaseVersion != latest {
		return VersionReceipt{}, ErrVersionConflict
	}
	if len(r.Files) == 0 || len(r.Files) > s.opts.MaxFiles || len(r.Message) > 4096 {
		return VersionReceipt{}, ErrVersionInvalid
	}
	if _, ok := r.Files[r.EntryPoint]; !ok {
		return VersionReceipt{}, fmt.Errorf("%w: entry point missing", ErrVersionInvalid)
	}
	m := storedManifest{r.EntryPoint, make(map[string]storedFile, len(r.Files))}
	blobs := make(map[string][]byte)
	var total int64
	for name, file := range r.Files {
		if !validVersionPath(name) || !validVersionMediaType(file.MediaType) {
			return VersionReceipt{}, fmt.Errorf("%w: unsafe file path or media type", ErrVersionInvalid)
		}
		total += int64(len(file.Content))
		if total > s.opts.MaxVersionBytes {
			return VersionReceipt{}, ErrVersionQuota
		}
		sum := sha256.Sum256(file.Content)
		hash := hex.EncodeToString(sum[:])
		m.Files[name] = storedFile{hash, file.MediaType}
		blobs[hash] = file.Content
	}
	// Attached files follow the version this one is made from: the head, or
	// the restored version. A source-only save therefore never drops them.
	filesFrom := latest
	if restored > 0 {
		filesFrom = restored
	}
	if err = checkSourcesAgainstFiles(ctx, tx, k, filesFrom, m.Files); err != nil {
		return VersionReceipt{}, err
	}
	attached, err := s.firstFiles(ctx, tx, k, latest, r.Attached, m.Files)
	if err != nil {
		return VersionReceipt{}, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return VersionReceipt{}, err
	}
	q, err := s.quota(ctx, tx, k)
	if err != nil {
		return VersionReceipt{}, err
	}
	createdAt := tsformat.Format(time.Now())
	additional := int64(len(raw) + len(r.Message) + len(actor) + len(createdAt) + 128)
	for hash, content := range blobs {
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_version_blobs WHERE workspace_id=? AND page_id=? AND hash=?`, k.WorkspaceID, k.PageID, hash).Scan(&count); err != nil {
			return VersionReceipt{}, err
		}
		if count == 0 {
			additional += int64(len(content))
		}
	}
	if q.UsedBytes+additional > s.opts.MaxHistoryBytes {
		return VersionReceipt{}, ErrVersionQuota
	}
	// The transaction's 32 MiB preflight cannot cover a large new blob. A
	// merge or engine snapshot can also grow beyond its upload reservation.
	if additional > 32<<20 && s.uploadLimit() == MaxWorkbookUploadBytes {
		if err := s.CheckWriteHeadroom(ctx, tx, additional); err != nil {
			return VersionReceipt{}, err
		}
	}
	for hash, content := range blobs {
		if content == nil {
			content = []byte{}
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO artifact_version_blobs(workspace_id,page_id,hash,content) VALUES(?,?,?,?)`, k.WorkspaceID, k.PageID, hash, content); err != nil {
			return VersionReceipt{}, err
		}
	}
	version := latest + 1
	if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,message,actor,created_at,restored_from) VALUES(?,?,?,?,?,?,?,?)`, k.WorkspaceID, k.PageID, version, string(raw), r.Message, actor, createdAt, restored); err != nil {
		return VersionReceipt{}, err
	}
	if err = carryVersionFiles(ctx, tx, k, filesFrom, version); err != nil {
		return VersionReceipt{}, err
	}
	if err = insertVersionFiles(ctx, tx, k, version, attached); err != nil {
		return VersionReceipt{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version,shared_version,content_type) VALUES(?,?,?,0,?) ON CONFLICT(workspace_id,page_id) DO UPDATE SET latest_version=excluded.latest_version`, k.WorkspaceID, k.PageID, version, s.opts.ContentType); err != nil {
		return VersionReceipt{}, err
	}
	receipt := VersionReceipt{version, actor}
	if r.Record != nil {
		if err = r.Record(ctx, tx, receipt); err != nil {
			return VersionReceipt{}, err
		}
	}
	return receipt, nil
}
func (s *VersionStore) Restore(ctx context.Context, k VersionKey, base, target int64, a VersionAuthorize) (out VersionReceipt, err error) {
	return s.RestoreRecorded(ctx, k, base, target, a, nil)
}

// RestoreRecorded is Restore with a VersionRequest.Record for the appended version.
func (s *VersionStore) RestoreRecorded(ctx context.Context, k VersionKey, base, target int64, a VersionAuthorize, record func(context.Context, *sql.Tx, VersionReceipt) error) (out VersionReceipt, err error) {
	err = s.writeTransaction(ctx, k, a, func(tx *sql.Tx, actor string) error {
		m, e := readVersion(ctx, tx, k, target)
		if e != nil {
			return e
		}
		out, e = s.publish(ctx, tx, k, VersionRequest{BaseVersion: base, EntryPoint: m.EntryPoint, Files: m.Files, Message: fmt.Sprintf("Restore version %d", target), Record: record}, actor, target)
		return e
	})
	if err != nil {
		return VersionReceipt{}, err
	}
	s.published(ctx, k, out)
	return
}
func (s *VersionStore) Share(ctx context.Context, k VersionKey, base, target int64, a VersionAuthorize) error {
	return s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error {
		latest, _, err := versionHead(ctx, tx, k)
		if err != nil {
			return err
		}
		if base != latest {
			return ErrVersionConflict
		}
		var found int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_versions WHERE workspace_id=? AND page_id=? AND version=?`, k.WorkspaceID, k.PageID, target).Scan(&found); err != nil {
			return err
		}
		if found != 1 {
			return ErrVersionNotFound
		}
		_, err = tx.ExecContext(ctx, `UPDATE artifact_version_heads SET shared_version=? WHERE workspace_id=? AND page_id=?`, target, k.WorkspaceID, k.PageID)
		return err
	})
}
func listVersions(ctx context.Context, tx *sql.Tx, k VersionKey) (out []VersionInfo, err error) {
	out = []VersionInfo{}
	rows, e := tx.QueryContext(ctx, `SELECT version,json_extract(manifest_json,'$.entry_point'),message,actor,created_at,restored_from FROM artifact_versions WHERE workspace_id=? AND page_id=? ORDER BY version DESC`, k.WorkspaceID, k.PageID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var v VersionInfo
		if e = rows.Scan(&v.Version, &v.EntryPoint, &v.Message, &v.Actor, &v.CreatedAt, &v.RestoredFrom); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *VersionStore) Versions(ctx context.Context, k VersionKey, a VersionAuthorize) (out []VersionInfo, err error) {
	err = s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error { var e error; out, e = listVersions(ctx, tx, k); return e })
	if err != nil {
		return nil, err
	}
	return
}

// versionRowsQuerier is the part of *sql.Tx the bounded history read needs.
type versionRowsQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// listRecentVersions scans at most limit+1 rows, newest first. The extra row
// only tells the caller that older versions exist.
func listRecentVersions(ctx context.Context, q versionRowsQuerier, k VersionKey, limit int) (out []VersionInfo, err error) {
	out = []VersionInfo{}
	rows, e := q.QueryContext(ctx, `SELECT v.version,json_extract(v.manifest_json,'$.entry_point'),v.message,v.actor,v.created_at,v.restored_from,
		COALESCE(json_extract(v.manifest_json,'$.files."'||json_extract(v.manifest_json,'$.entry_point')||'".hash'),''),
		COALESCE((SELECT length(b.content) FROM artifact_version_blobs b WHERE b.workspace_id=v.workspace_id AND b.page_id=v.page_id AND b.hash=json_extract(v.manifest_json,'$.files."'||json_extract(v.manifest_json,'$.entry_point')||'".hash')),0)
		FROM artifact_versions v WHERE v.workspace_id=? AND v.page_id=? ORDER BY version DESC LIMIT ?`, k.WorkspaceID, k.PageID, limit+1)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var v VersionInfo
		if e = rows.Scan(&v.Version, &v.EntryPoint, &v.Message, &v.Actor, &v.CreatedAt, &v.RestoredFrom, &v.EntryHash, &v.EntrySize); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// RecentVersions lists at most limit versions, newest first, under the same
// live authority and writer fence as Read, so a listing is ordered against a
// concurrent revocation exactly like a document read. The bound is applied in
// SQL; truncated reports that older versions exist (and remain stored).
func (s *VersionStore) RecentVersions(ctx context.Context, k VersionKey, limit int, a VersionAuthorize) (out []VersionInfo, truncated bool, err error) {
	if limit < 1 || limit > 1000 {
		return nil, false, fmt.Errorf("%w: history limit", ErrVersionInvalid)
	}
	err = s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error {
		var e error
		out, e = listRecentVersions(ctx, tx, k, limit)
		return e
	})
	if err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		out, truncated = out[:limit], true
	}
	return
}

var _ RevisionStorage[VersionKey, VersionRequest, VersionState, VersionReceipt, VersionAuthorize] = (*VersionStore)(nil)

// Quota reports history capacity under live read authority, without materializing
// current file contents. History is retained when further publishing is refused.
func (s *VersionStore) Quota(ctx context.Context, k VersionKey, a VersionAuthorize) (out VersionQuota, err error) {
	err = s.transaction(ctx, k, a, func(tx *sql.Tx, _ string) error { var e error; out, e = s.quota(ctx, tx, k); return e })
	if err != nil {
		return VersionQuota{}, err
	}
	return
}

// VersionSelection is chosen only by host authority, never directly by an
// untrusted reader. SharedOnly additionally enforces the live shared pin.
type VersionSelection struct {
	Version                    int64
	SharedOnly, IncludeHistory bool
}
type VersionViewAuthorize func(context.Context, *sql.Tx) (string, VersionSelection, error)
type VersionView struct {
	State    VersionState
	Versions []VersionInfo
	// Attached lists the files attached to the selected version.
	Attached []AttachedFile
	// Retention is a dry-run preview of DefaultRetentionPolicy, present only
	// with full owner history. Nothing it lists has been or will be deleted here.
	Retention *RetentionPreview
}

// stableSelection adapts a view authority to VersionAuthorize, storing its
// selection and refusing one that changes between the two authority checks.
func stableSelection(a VersionViewAuthorize, selection *VersionSelection) VersionAuthorize {
	selectedOnce := false
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, chosen, e := a(ctx, tx)
		if e != nil {
			return "", e
		}
		// A same-actor downgrade must not release an earlier owner's snapshot.
		if selectedOnce && chosen != *selection {
			return "", ErrVersionAuthority
		}
		*selection = chosen
		selectedOnce = true
		return actor, nil
	}
}

// View releases one consistent authorized snapshot: manifest, shared/latest
// heads, quota and optional history all come from the same writer-fenced tx.
func (s *VersionStore) View(ctx context.Context, k VersionKey, a VersionViewAuthorize) (out VersionView, err error) {
	if a == nil {
		return VersionView{}, fmt.Errorf("%w: view authority required", ErrVersionInvalid)
	}
	var selection VersionSelection
	err = s.transaction(ctx, k, stableSelection(a, &selection), func(tx *sql.Tx, _ string) error {
		var e error
		out.State.LatestVersion, out.State.SharedVersion, e = versionHead(ctx, tx, k)
		if e != nil {
			return e
		}
		if out.State.LatestVersion == 0 {
			return ErrVersionNotFound
		}
		selected := selection.Version
		if selected < 0 {
			return ErrVersionInvalid
		}
		if selection.SharedOnly {
			if out.State.SharedVersion == 0 || selected != 0 && selected != out.State.SharedVersion {
				return ErrVersionNotFound
			}
			selected = out.State.SharedVersion
			out.State.LatestVersion = selected
			out.State.Quota = VersionQuota{Retention: "shared-version-only"}
		} else {
			if selected == 0 {
				selected = out.State.LatestVersion
			}
			out.State.Quota, e = s.quota(ctx, tx, k)
			if e != nil {
				return e
			}
		}
		out.State.Manifest, e = readVersion(ctx, tx, k, selected)
		if e != nil {
			return e
		}
		if out.Attached, e = versionFiles(ctx, tx, k, selected); e != nil {
			return e
		}
		out.Versions = []VersionInfo{{Version: out.State.Manifest.Version, EntryPoint: out.State.Manifest.EntryPoint, Message: out.State.Manifest.Message, Actor: out.State.Manifest.Actor, CreatedAt: out.State.Manifest.CreatedAt, RestoredFrom: out.State.Manifest.RestoredFrom}}
		if selection.IncludeHistory && !selection.SharedOnly {
			out.Versions, e = listVersions(ctx, tx, k)
			if e != nil {
				return e
			}
			preview := PlanRetention(out.Versions, out.State.LatestVersion, out.State.SharedVersion, time.Now(), DefaultRetentionPolicy)
			if s.opts.ContentType == "gridcraft" {
				var source int64
				e = tx.QueryRowContext(ctx, "SELECT source_version FROM craft_workbook_migrations WHERE workspace_id=? AND page_id=?", k.WorkspaceID, k.PageID).Scan(&source)
				if e != nil && !errors.Is(e, sql.ErrNoRows) {
					return e
				}
				preview.WouldThin = slices.DeleteFunc(preview.WouldThin, func(version int64) bool { return version == source })
				preview.Retained = preview.Total - len(preview.WouldThin)
			}
			out.Retention = &preview
		}
		return e
	})
	if err != nil {
		return VersionView{}, err
	}
	return
}
