package artifacts

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

const (
	MaxDataDocumentBytes         = 256 << 10
	MaxDataBatchWrites           = 50
	MaxDataBatchBytes            = 1 << 20
	MaxDataCollectionBytes       = 8 << 20
	MaxDataCollections           = 32
	MaxDataDocuments             = 4096
	MaxDataVersion         int64 = 9007199254740991
)

var (
	ErrDataInvalid  = errors.New("invalid artifact dataset request")
	ErrDataConflict = errors.New("artifact document version conflict")
	ErrDataQuota    = errors.New("artifact dataset quota exceeded")
	// ErrDataRefreshing: rows are not deleted while a producer run counts on them.
	ErrDataRefreshing = errors.New("artifact dataset is being refreshed")
)

// DataOptions configures a DataStore. Run limits left zero use the
// DefaultDataRuns* defaults; they are server settings, not API contract.
type DataOptions struct {
	Enabled    bool
	RunsKept   int
	RunsActive int
	RunKeyTTL  time.Duration
	// RunStalledAfter is reported to clients, and a run this old no longer keeps
	// the owner from deciding what clients see; the server never ends a run.
	RunStalledAfter time.Duration
	// SignedIn: the caller is a person in a session of their own, so what they
	// write as the owner of the artifact is as good as shown by them.
	SignedIn bool
	// Waits decides, in the transaction of a write by an agent, whether clients
	// see what it writes only after the owner. Rows of a batch are held back
	// from clients; the text of an entry becomes a proposal.
	Waits func(ctx context.Context, tx *sql.Tx) (bool, error)
	// TeamPhotos: in an artifact without clients, photos an agent adds to an
	// entry the team has do not wait. They are stored as if the owner had
	// accepted them, so clients who come later do not see them.
	TeamPhotos bool
	// ReadWaiting runs in the transaction of a Read that returns rows clients
	// don't see yet, with who wrote each last. Its error fails the read.
	ReadWaiting func(ctx context.Context, tx *sql.Tx, writers []string) error
	// ReadSet gets what the owner decides about when the rows of a Read wait as
	// a whole.
	ReadSet **WaitingSet
	// HeldBack runs in the transaction of a write by actor to a row clients see:
	// they do not get what it changed. Its error undoes the write.
	HeldBack func(ctx context.Context, tx *sql.Tx, actor, collection, document string) error
}
type DataWrite struct {
	ID        string          `json:"id"`
	IfVersion int64           `json:"ifVersion"`
	Value     json.RawMessage `json:"value"`
}
type DataDocument struct {
	ID        string          `json:"id"`
	Version   int64           `json:"version"`
	Value     json.RawMessage `json:"value"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt string          `json:"updated_at"`
	// Photos are kept beside the value.
	Photos []EntryPhoto `json:"-"`
	// Show is whether clients may see the row; it is empty for a row that was
	// never held back: it had no photos and no write to it had to wait.
	Show ShowState `json:"-"`
	// Older: the row waits since before the server kept why, so its owner either
	// has not decided or has hidden it.
	Older bool `json:"-"`
	// Earlier: the row waits, and clients see the form approved last.
	Earlier bool `json:"-"`

	// KeptHidden: the owner has hidden the row by itself.
	KeptHidden bool `json:"-"`
	pending    bool // it waits, and the owner has not hidden it
	held       bool // clients saw it until this write
}
type DataCollection struct {
	Name      string `json:"name"`
	Documents int    `json:"documents"`
	Bytes     int64  `json:"bytes"`
}
type DataStore struct {
	db   *sql.DB
	opts DataOptions
}

func NewDataStore(db *sql.DB, opts DataOptions) *DataStore { return &DataStore{db: db, opts: opts} }

var dataIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// ValidDataName reports whether name can be a collection or a document ID.
func ValidDataName(name string) bool { return dataIdentifier.MatchString(name) }

// transaction reuses the existing VersionStore durability, writer fence and
// before/after authority checks. Data never changes a code manifest or its pins.
// A reader's callback must check its collection allowlist against the selected
// shared manifest in this transaction, alongside current Page access.
func (s *DataStore) transaction(ctx context.Context, key VersionKey, auth VersionAuthorize, fn func(*sql.Tx, string) error) error {
	if s == nil || s.db == nil || !s.opts.Enabled {
		return ErrDisabled
	}
	return NewVersionStore(s.db, VersionOptions{Enabled: true}).transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		var found int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_version_heads WHERE workspace_id=? AND page_id=? AND content_type='artifact_project'`, key.WorkspaceID, key.PageID).Scan(&found); err != nil {
			return err
		}
		if found != 1 {
			return ErrVersionNotFound
		}
		if len(actor) > 256 || !utf8.ValidString(actor) {
			return ErrDataInvalid
		}
		return fn(tx, actor)
	})
}

// Batch creates a collection implicitly and atomically upserts documents. Zero
// ifVersion means absent; positive values must match the exact stored counter.
// A document that comes again after it was deleted goes on from its old version.
// Input has no attribution fields: the current host authority supplies them.
func (s *DataStore) Batch(ctx context.Context, key VersionKey, collection string, writes []DataWrite, auth VersionAuthorize) ([]DataDocument, error) {
	out, _, err := s.BatchGeneration(ctx, key, collection, writes, "", 0, auth)
	return out, err
}

// BatchGeneration is Batch that also returns the collection's data generation
// after the batch. When runID is set, the authenticated starter must own the
// active run and its previous generation must still be current.
func (s *DataStore) BatchGeneration(ctx context.Context, key VersionKey, collection string, writes []DataWrite, runID string, codeVersion int64, auth VersionAuthorize) ([]DataDocument, int64, error) {
	if s == nil || s.db == nil || !s.opts.Enabled {
		return nil, 0, ErrDisabled
	}
	if (runID != "" && (!validDataRunID(runID) || codeVersion < 1 || codeVersion > MaxDataVersion)) || !dataIdentifier.MatchString(collection) || len(writes) == 0 || len(writes) > MaxDataBatchWrites {
		return nil, 0, ErrDataInvalid
	}
	seen := map[string]bool{}
	// Batch receives writes, not the code base_version. Account the smallest
	// valid request envelope here; ingress codecs separately bound the actual
	// whole request. Encode metadata only so value whitespace, Unicode and
	// numeric lexemes retain their original byte cost.
	batchBytes := len(`{"base_version":1,"documents":[]}`)
	if runID != "" {
		batchBytes += len(`,"run_id":""`) + len(runID)
	}
	for i, w := range writes {
		if !dataIdentifier.MatchString(w.ID) || seen[w.ID] || w.IfVersion < 0 || w.IfVersion >= MaxDataVersion {
			return nil, 0, ErrDataInvalid
		}
		seen[w.ID] = true
		if len(w.Value) > MaxDataDocumentBytes {
			return nil, 0, ErrDataQuota
		}
		if !validDataObject(w.Value) {
			return nil, 0, ErrDataInvalid
		}
		metadata, err := json.Marshal(DataWrite{ID: w.ID, IfVersion: w.IfVersion, Value: json.RawMessage(`{}`)})
		if err != nil {
			return nil, 0, ErrDataInvalid
		}
		batchBytes += len(metadata) - len(`{}`) + len(w.Value)
		if i > 0 {
			batchBytes++ // comma between document objects
		}
		if batchBytes > MaxDataBatchBytes {
			return nil, 0, ErrDataQuota
		}
	}
	var out []DataDocument
	var generation int64
	err := s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		if runID != "" {
			run, err := scanDataRun(tx.QueryRowContext(ctx, `SELECT `+dataRunColumns+` FROM artifact_data_runs WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, key.WorkspaceID, key.PageID, collection, runID))
			if errors.Is(err, sql.ErrNoRows) || (err == nil && run.StartedBy != actor) {
				return ErrDataRunNotFound
			}
			if err != nil {
				return err
			}
			if run.CodeVersion != codeVersion {
				return ErrDataRunCodeVersion
			}
			if run.State != "running" {
				return ErrDataRunGeneration
			}
			current, err := dataGeneration(ctx, tx, key, collection)
			if err != nil {
				return err
			}
			expected := run.StartGeneration
			if run.writtenGeneration.Valid {
				expected = run.writtenGeneration.Int64
			}
			if current != expected {
				return ErrDataRunGeneration
			}
		}
		if err := ConsumeStorageUpload(ctx, tx, key); err != nil {
			return err
		}
		owner, err := s.ownerInPersonTx(ctx, tx, key, actor)
		if err != nil {
			return err
		}
		holds := holdNone
		if !owner {
			holds = holdShown
			if s.opts.Waits != nil {
				waits, err := s.opts.Waits(ctx, tx)
				if err != nil {
					return err
				}
				if waits {
					holds = holdAll
				}
			}
		}
		if out, err = writeDataRows(ctx, tx, key, collection, writes, actor, holds); err != nil {
			return err
		}
		for _, d := range out {
			if err = s.heldBack(ctx, tx, d.held, actor, collection, d.ID); err != nil {
				return err
			}
		}
		if err = attachPhotos(ctx, tx, key, collection, out); err != nil {
			return err
		}
		var genErr error
		generation, genErr = dataGeneration(ctx, tx, key, collection)
		if genErr != nil || runID == "" {
			return genErr
		}
		_, genErr = tx.ExecContext(ctx, `UPDATE artifact_data_runs SET written_generation=? WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, generation, key.WorkspaceID, key.PageID, collection, runID)
		return genErr
	})
	if err != nil {
		return nil, 0, err
	}
	return out, generation, nil
}

// WriteFirstRows stores the rows a new App starts with, in the transaction that
// saves its first version. The caller has checked the authority there and has
// decoded the rows with DecodeDataBatch.
func WriteFirstRows(ctx context.Context, tx *sql.Tx, key VersionKey, rows map[string][]DataWrite, actor string) error {
	for _, collection := range slices.Sorted(maps.Keys(rows)) {
		if !dataIdentifier.MatchString(collection) {
			return ErrDataInvalid
		}
		if _, err := writeDataRows(ctx, tx, key, collection, rows[collection], actor, holdNone); err != nil {
			return err
		}
	}
	return nil
}

// writeDataRows is the one place that stores rows, for a batch and for a form.
// The caller has checked the authority in this transaction. holds says which of
// them clients get later; once the data of a chart waits, all of them do.
func writeDataRows(ctx context.Context, tx *sql.Tx, key VersionKey, collection string, writes []DataWrite, actor string, holds hold) ([]DataDocument, error) {
	var out []DataDocument
	if err := CheckStorageHeadroom(ctx, tx, MaxDataBatchBytes); err != nil {
		return nil, err
	}

	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_data_collections WHERE workspace_id=? AND page_id=? AND name=?)`, key.WorkspaceID, key.PageID, collection).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_data_collections WHERE workspace_id=? AND page_id=?`, key.WorkspaceID, key.PageID).Scan(&count); err != nil {
			return nil, err
		}
		if count >= MaxDataCollections {
			return nil, ErrDataQuota
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_data_collections(workspace_id,page_id,name) VALUES(?,?,?)`, key.WorkspaceID, key.PageID, collection); err != nil {
			return nil, err
		}
	}
	sets, err := setsTx(ctx, tx, key, collection)
	if err != nil {
		return nil, err
	}
	if set := sets[collection]; set.blocked() || holds == holdShown && set.shown {
		holds = holdAll
	}
	ids := make([]string, len(writes))
	for i, w := range writes {
		ids[i] = w.ID
	}
	var held map[string]bool
	if holds != holdNone {
		if held, err = holdRowsTx(ctx, tx, key, collection, ids, holds == holdShown, true); err != nil {
			return nil, err
		}
	}
	stamp := tsformat.Format(time.Now().UTC())
	for _, w := range writes {
		var version int64
		err := tx.QueryRowContext(ctx, `SELECT version FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, key.WorkspaceID, key.PageID, collection, w.ID).Scan(&version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if version != w.IfVersion {
			return nil, ErrDataConflict
		}
		if version == 0 {
			if err := tx.QueryRowContext(ctx, `SELECT version_floor FROM artifact_data_collections WHERE workspace_id=? AND page_id=? AND name=?`, key.WorkspaceID, key.PageID, collection).Scan(&version); err != nil {
				return nil, err
			}
			if version >= MaxDataVersion {
				return nil, ErrDataQuota
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(workspace_id,page_id,collection,id) DO UPDATE SET version=excluded.version,value_json=excluded.value_json,updated_by=excluded.updated_by,updated_at=excluded.updated_at`, key.WorkspaceID, key.PageID, collection, w.ID, version+1, string(w.Value), actor, stamp); err != nil {
			return nil, err
		}
		out = append(out, DataDocument{ID: w.ID, Version: version + 1, Value: bytes.Clone(w.Value), UpdatedBy: actor, UpdatedAt: stamp, held: held[w.ID]})
	}
	if holds == holdAll { // the new ones
		if _, err = holdRowsTx(ctx, tx, key, collection, ids, false, false); err != nil {
			return nil, err
		}
	}
	var count int
	var size int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(length(CAST(value_json AS BLOB))),0) FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=?`, key.WorkspaceID, key.PageID, collection).Scan(&count, &size); err != nil {
		return nil, err
	}
	if count > MaxDataDocuments || size > MaxDataCollectionBytes {
		return nil, ErrDataQuota
	}
	return out, nil
}

func (s *DataStore) Read(ctx context.Context, key VersionKey, collection string, auth VersionAuthorize) ([]DataDocument, error) {
	if s == nil || s.db == nil || !s.opts.Enabled {
		return nil, ErrDisabled
	}
	if !dataIdentifier.MatchString(collection) {
		return nil, ErrDataInvalid
	}
	out := []DataDocument{}
	err := s.transaction(ctx, key, auth, func(tx *sql.Tx, _ string) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,version,value_json,updated_by,updated_at FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? ORDER BY id LIMIT ?`, key.WorkspaceID, key.PageID, collection, MaxDataDocuments+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		size := 0
		for rows.Next() {
			var doc DataDocument
			var raw string
			if err := rows.Scan(&doc.ID, &doc.Version, &raw, &doc.UpdatedBy, &doc.UpdatedAt); err != nil {
				return err
			}
			size += len(raw)
			if len(raw) > MaxDataDocumentBytes || size > MaxDataCollectionBytes || len(out) >= MaxDataDocuments {
				return ErrDataQuota
			}
			if doc.Version < 1 || doc.Version > MaxDataVersion || !validDataObject([]byte(raw)) {
				return ErrDataInvalid
			}
			doc.Value = json.RawMessage(raw)
			out = append(out, doc)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := attachPhotos(ctx, tx, key, collection, out); err != nil {
			return err
		}
		if s.opts.ReadSet != nil {
			if *s.opts.ReadSet, err = s.waitingSetTx(ctx, tx, key, collection, out); err != nil {
				return err
			}
		}
		if s.opts.ReadWaiting == nil {
			return nil
		}
		var writers []string
		for _, doc := range out {
			if doc.Show == ShowWaits {
				writers = append(writers, doc.UpdatedBy)
			}
		}
		if len(writers) == 0 {
			return nil
		}
		return s.opts.ReadWaiting(ctx, tx, writers)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Collections is intended for an owner/agent enumerating its dataset names.
// A shared-reader API must use Read with an exact collection-scoped callback;
// enumeration itself is not a grant to inspect unshared collections.
func (s *DataStore) Collections(ctx context.Context, key VersionKey, auth VersionAuthorize) ([]DataCollection, error) {
	out := []DataCollection{}
	err := s.transaction(ctx, key, auth, func(tx *sql.Tx, _ string) error {
		rows, err := tx.QueryContext(ctx, `SELECT c.name,count(d.id),coalesce(sum(length(CAST(d.value_json AS BLOB))),0) FROM artifact_data_collections c LEFT JOIN artifact_data_documents d ON d.workspace_id=c.workspace_id AND d.page_id=c.page_id AND d.collection=c.name WHERE c.workspace_id=? AND c.page_id=? GROUP BY c.name ORDER BY c.name LIMIT ?`, key.WorkspaceID, key.PageID, MaxDataCollections+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c DataCollection
			if err := rows.Scan(&c.Name, &c.Documents, &c.Bytes); err != nil {
				return err
			}
			if len(out) >= MaxDataCollections {
				return ErrDataQuota
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Validate without decoding numbers into float64 or rewriting caller JSON.
// Duplicate decoded object keys and excessive nesting are rejected everywhere.
func validDataObject(raw []byte) bool {
	if !utf8.Valid(raw) || !json.Valid(raw) || len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if dataJSONValue(d, 0) != nil {
		return false
	}
	_, err := d.Token()
	return errors.Is(err, io.EOF)
}
func dataJSONValue(d *json.Decoder, depth int) error {
	if depth > 64 {
		return ErrDataInvalid
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return ErrDataInvalid
			}
			seen[name] = true
			if err := dataJSONValue(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := dataJSONValue(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%w: unexpected JSON delimiter", ErrDataInvalid)
	}
	_, err = d.Token()
	return err
}
