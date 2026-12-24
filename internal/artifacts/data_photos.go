package artifacts

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// MaxEntryPhotos is how many photos one row may have.
const MaxEntryPhotos = 10

// ShowState says whether clients of the artifact may see a row.
type ShowState string

const (
	ShowWaits ShowState = "waits"
	ShowShown ShowState = "shown"
)

// EntryPhoto is one photo of a row, in two cleaned copies. The sizes are
// needed to store it and are not read back.
type EntryPhoto struct {
	SHA256, SmallSHA256     string
	MediaType, Alt          string
	Width, Height           int
	SmallWidth, SmallHeight int
	Size, SmallSize         int64
	// SourceSHA256 is the digest of the file a person sent; never read back.
	SourceSHA256 string
}

func (p EntryPhoto) same(q EntryPhoto) bool {
	p.Size, p.SmallSize, q.Size, q.SmallSize = 0, 0, 0, 0
	return p == q
}

// ClientPhotosTx reads the photos clients see of all rows of a collection, by
// row and in order.
func ClientPhotosTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection string) (map[string][]EntryPhoto, error) {
	return photosTx(ctx, tx, "artifact_client_photos", key, collection, "")
}

// ShownPhotoTx finds one copy of a photo by its digest in the rows of these
// collections that clients may see.
func ShownPhotoTx(ctx context.Context, tx *sql.Tx, key VersionKey, collections []string, sha string) (AttachedFile, error) {
	for _, collection := range collections {
		var media string
		var size int64
		err := tx.QueryRowContext(ctx, `SELECT p.media_type,b.size_bytes FROM artifact_client_photos p
			JOIN artifact_file_blobs b ON b.workspace_id=p.workspace_id AND b.page_id=p.page_id AND b.sha256=?4
			WHERE p.workspace_id=?1 AND p.page_id=?2 AND p.collection=?3 AND ?4 IN (p.sha256,p.small_sha256) LIMIT 1`, key.WorkspaceID, key.PageID, collection, sha).Scan(&media, &size)
		if err == nil {
			return photoFile(sha, media, size), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return AttachedFile{}, err
		}
	}
	return AttachedFile{}, ErrVersionNotFound
}

func photoFile(sha, media string, size int64) AttachedFile {
	file := AttachedFile{Path: "photo.jpg", SHA256: sha, MediaType: media, Size: size}
	if media == "image/png" {
		file.Path = "photo.png"
	}
	return file
}

// entryPhotosTx reads the photos of the rows of a collection, or of one row,
// by row and in order.
func entryPhotosTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document string) (map[string][]EntryPhoto, error) {
	return photosTx(ctx, tx, "artifact_entry_photos", key, collection, document)
}

func photosTx(ctx context.Context, tx *sql.Tx, from string, key VersionKey, collection, document string) (map[string][]EntryPhoto, error) {
	rows, err := tx.QueryContext(ctx, `SELECT document_id,sha256,width,height,small_sha256,small_width,small_height,media_type,alt FROM `+from+`
		WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND (?4='' OR document_id=?4) ORDER BY document_id,position`, key.WorkspaceID, key.PageID, collection, document)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	photos := map[string][]EntryPhoto{}
	for rows.Next() {
		var id string
		var p EntryPhoto
		if err := rows.Scan(&id, &p.SHA256, &p.Width, &p.Height, &p.SmallSHA256, &p.SmallWidth, &p.SmallHeight, &p.MediaType, &p.Alt); err != nil {
			return nil, err
		}
		photos[id] = append(photos[id], p)
	}
	return photos, rows.Err()
}

// attachPhotos completes rows that were read or written in tx.
func attachPhotos(ctx context.Context, tx *sql.Tx, key VersionKey, collection string, documents []DataDocument) error {
	if len(documents) == 0 {
		return nil
	}
	only := ""
	if len(documents) == 1 {
		only = documents[0].ID
	}
	photos, err := entryPhotosTx(ctx, tx, key, collection, only)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,awaits_show,COALESCE(client_state,''),EXISTS(SELECT 1 FROM artifact_entry_approved a WHERE a.workspace_id=d.workspace_id AND a.page_id=d.page_id AND a.collection=d.collection AND a.document_id=d.id)
		FROM artifact_data_documents d WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND (?4='' OR id=?4) AND (awaits_show=1 OR shown_at IS NOT NULL)`, key.WorkspaceID, key.PageID, collection, only)
	if err != nil {
		return err
	}
	defer rows.Close()
	states := map[string]DataDocument{}
	for rows.Next() {
		var id, state string
		var waits, earlier bool
		if err := rows.Scan(&id, &waits, &state, &earlier); err != nil {
			return err
		}
		s := DataDocument{Show: ShowShown}
		if waits {
			s = DataDocument{Show: ShowWaits, Older: state == "", Earlier: earlier, KeptHidden: state == "hidden", pending: state == "pending"}
		}
		states[id] = s
	}
	for i := range documents {
		d := &documents[i]
		s := states[d.ID]
		d.Photos, d.Show, d.Older, d.Earlier, d.KeptHidden, d.pending = photos[d.ID], s.Show, s.Older, s.Earlier, s.KeptHidden, s.pending
	}
	return rows.Err()
}

// insertEntryPhoto stores one photo of a row.
func insertEntryPhoto(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document, actor string, position int, p EntryPhoto) error {
	if err := keepPhotoCopies(ctx, tx, key, p); err != nil {
		return err
	}
	source := sql.NullString{String: p.SourceSHA256, Valid: p.SourceSHA256 != ""}
	_, err := tx.ExecContext(ctx, `INSERT INTO artifact_entry_photos(workspace_id,page_id,collection,document_id,position,sha256,width,height,small_sha256,small_width,small_height,media_type,alt,added_by,added_at,source_sha256) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key.WorkspaceID, key.PageID, collection, document, position, p.SHA256, p.Width, p.Height, p.SmallSHA256, p.SmallWidth, p.SmallHeight, p.MediaType, p.Alt, actor, tsformat.Format(time.Now().UTC()), source)
	return err
}

// keepPhotoCopies records both copies as used by the artifact and keeps it
// within its limit.
func keepPhotoCopies(ctx context.Context, tx *sql.Tx, key VersionKey, p EntryPhoto) error {
	var added int64
	for _, blob := range []struct {
		sha  string
		size int64
	}{{p.SHA256, p.Size}, {p.SmallSHA256, p.SmallSize}} {
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,?,?,?)`, key.WorkspaceID, key.PageID, blob.sha, blob.size)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		added += n * blob.size
	}
	var used int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes),0) FROM artifact_file_blobs WHERE workspace_id=? AND page_id=?`, key.WorkspaceID, key.PageID).Scan(&used); err != nil {
		return err
	}
	if added > 0 && used > maxAttachedHistoryBytes {
		return &AttachedFileLimitError{Limit: LimitHistoryBytes, Used: used - added, Needed: used, Allowed: maxAttachedHistoryBytes}
	}
	return nil
}

// showRow lets clients see a row that waits, decided by user. A row that was
// never held back is left alone. It reports whether that changed anything.
func showRow(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document, user string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE artifact_data_documents SET awaits_show=0,client_state=NULL,shown_at=?,shown_by_user_id=? WHERE awaits_show=1 AND workspace_id=? AND page_id=? AND collection=? AND id=?`, tsformat.Format(time.Now().UTC()), user, key.WorkspaceID, key.PageID, collection, document)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// hideRow keeps a row from clients because its owner says so. Like showRow it
// leaves a row alone that was never held back.
func hideRow(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE artifact_data_documents SET awaits_show=1,client_state='hidden',shown_at=NULL,shown_by_user_id=NULL WHERE (awaits_show=1 OR shown_at IS NOT NULL) AND client_state IS NOT 'hidden' AND workspace_id=? AND page_id=? AND collection=? AND id=?`, key.WorkspaceID, key.PageID, collection, document)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *DataStore) heldBack(ctx context.Context, tx *sql.Tx, held bool, actor, collection, document string) error {
	if !held || s.opts.HeldBack == nil {
		return nil
	}
	return s.opts.HeldBack(ctx, tx, actor, collection, document)
}

// ShowEntry lets clients see a row with its photos, or hides it from them
// again. auth names the user who decides it. ifVersion names the row as the
// caller saw it, so nothing else is shown than what they looked at. Doing it
// again changes nothing; audit runs only with a change.
func (s *DataStore) ShowEntry(ctx context.Context, key VersionKey, collection, document string, ifVersion int64, shown bool, auth VersionAuthorize, audit func(ctx context.Context, tx *sql.Tx, actor string, photos int) error) (out DataDocument, err error) {
	if !dataIdentifier.MatchString(collection) || !dataIdentifier.MatchString(document) || ifVersion < 1 {
		return out, ErrDataInvalid
	}
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		if out, err = rowTx(ctx, tx, key, collection, document); err != nil {
			return err
		}
		if out.Version != ifVersion {
			return ErrDataConflict
		}
		sets, err := setsTx(ctx, tx, key, collection)
		if err != nil {
			return err
		}
		if sets[collection].blocked() {
			return ErrEntryInSet
		}
		var changed bool
		if shown {
			changed, err = showRow(ctx, tx, key, collection, document, actor)
		} else {
			changed, err = hideRow(ctx, tx, key, collection, document)
		}
		if err != nil {
			return err
		}
		if out, err = rowTx(ctx, tx, key, collection, document); err != nil {
			return err
		}
		if out.Show == "" { // never held back
			return ErrVersionNotFound
		}
		if !changed {
			return nil
		}
		return audit(ctx, tx, actor, len(out.Photos))
	})
	return out, err
}

// rowTx reads one row with its photos.
func rowTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document string) (DataDocument, error) {
	out, raw := []DataDocument{{ID: document}}, ""
	d := &out[0]
	err := tx.QueryRowContext(ctx, `SELECT version,value_json,updated_by,updated_at FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, key.WorkspaceID, key.PageID, collection, document).Scan(&d.Version, &raw, &d.UpdatedBy, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DataDocument{}, ErrVersionNotFound
	}
	if err != nil {
		return DataDocument{}, err
	}
	d.Value = []byte(raw)
	err = attachPhotos(ctx, tx, key, collection, out)
	return out[0], err
}

// ErrEntryPhotosFull: the row has MaxEntryPhotos already.
var ErrEntryPhotosFull = errors.New("the entry has as many photos as it can hold")

// CheckPhoto reads the row a photo is meant for. repeated: a photo made of the
// file with this digest is there already. source is empty before the file is.
func (s *DataStore) CheckPhoto(ctx context.Context, key VersionKey, collection, document, source string, auth VersionAuthorize) (out DataDocument, repeated bool, err error) {
	if !dataIdentifier.MatchString(collection) || !dataIdentifier.MatchString(document) {
		return out, false, ErrDataInvalid
	}
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, _ string) error {
		out, repeated, err = photoRowTx(ctx, tx, key, collection, document, source)
		return err
	})
	return out, repeated, err
}

func photoRowTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document, source string) (out DataDocument, repeated bool, err error) {
	if out, err = rowTx(ctx, tx, key, collection, document); err != nil || source == "" {
		return out, false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_entry_photos WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=? AND source_sha256=?)`, key.WorkspaceID, key.PageID, collection, document, source).Scan(&repeated)
	if err == nil && !repeated && len(out.Photos) >= MaxEntryPhotos {
		err = ErrEntryPhotosFull
	}
	return out, repeated, err
}

// AddPhoto puts a photo a person sent behind those of the row. The same file
// again adds nothing. The row counts as changed by that person, so an agent no
// longer writes it, and gets a new version, so nobody shows it to clients
// without having seen the photo. Clients who see it get the photo only when its
// owner, signed in, chose it; otherwise they go on seeing the row without it. audit runs only with a change.
func (s *DataStore) AddPhoto(ctx context.Context, key VersionKey, collection, document string, photo EntryPhoto, auth VersionAuthorize, audit func(ctx context.Context, tx *sql.Tx, actor string, version int64) error) (out DataDocument, err error) {
	if !dataIdentifier.MatchString(collection) || !dataIdentifier.MatchString(document) || photo.SourceSHA256 == "" {
		return out, ErrDataInvalid
	}
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		row, repeated, err := photoRowTx(ctx, tx, key, collection, document, photo.SourceSHA256)
		if err != nil || repeated {
			out = row
			return err
		}
		var position int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position)+1,0) FROM artifact_entry_photos WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=?`, key.WorkspaceID, key.PageID, collection, document).Scan(&position); err != nil {
			return err
		}
		owner, err := s.ownerInPersonTx(ctx, tx, key, actor)
		if err != nil {
			return err
		}
		var held map[string]bool
		if !owner {
			if held, err = holdRowsTx(ctx, tx, key, collection, []string{document}, false, true); err != nil {
				return err
			}
		}
		if err := insertEntryPhoto(ctx, tx, key, collection, document, actor, position, photo); err != nil {
			return err
		}
		if out, err = photoChangedTx(ctx, tx, key, collection, row, actor, owner); err != nil {
			return err
		}
		if err := s.heldBack(ctx, tx, held[document], actor, collection, document); err != nil {
			return err
		}
		return audit(ctx, tx, actor, out.Version)
	})
	return out, err
}

// RemovePhoto takes the photo with this digest from the row. Clients lose it at
// once too, whoever removes it, and see the rest as before. ifVersion names the
// row as the caller saw it.
func (s *DataStore) RemovePhoto(ctx context.Context, key VersionKey, collection, document, sha string, ifVersion int64, auth VersionAuthorize, audit func(ctx context.Context, tx *sql.Tx, actor string, version int64) error) (out DataDocument, err error) {
	if !dataIdentifier.MatchString(collection) || !dataIdentifier.MatchString(document) || ifVersion < 1 {
		return out, ErrDataInvalid
	}
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		row, err := rowTx(ctx, tx, key, collection, document)
		if err != nil {
			return err
		}
		if row.Version != ifVersion {
			return ErrDataConflict
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_photos WHERE rowid=(SELECT rowid FROM artifact_entry_photos WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=? AND ? IN (sha256,small_sha256) ORDER BY position LIMIT 1)`, key.WorkspaceID, key.PageID, collection, document, sha)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, ErrVersionNotFound)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_approved_photos WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=? AND ? IN (sha256,small_sha256)`, key.WorkspaceID, key.PageID, collection, document, sha); err != nil {
			return err
		}
		owner, err := s.ownerInPersonTx(ctx, tx, key, actor)
		if err != nil {
			return err
		}
		if out, err = photoChangedTx(ctx, tx, key, collection, row, actor, owner); err != nil {
			return err
		}
		return audit(ctx, tx, actor, out.Version)
	})
	return out, err
}

// photoChangedTx gives row, whose photos have just changed, its next version.
func photoChangedTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection string, row DataDocument, actor string, owner bool) (DataDocument, error) {
	if row.Version >= MaxDataVersion {
		return row, ErrDataQuota
	}
	now := tsformat.Format(time.Now().UTC())
	set, args := ``, []any{}
	if owner {
		// A row that waits goes on waiting. One that never had a photo has not
		// been held back, and its owner has seen what they add.
		set, args = `shown_at=CASE WHEN awaits_show=1 THEN NULL ELSE COALESCE(shown_at,?) END,shown_by_user_id=CASE WHEN awaits_show=1 THEN NULL WHEN shown_at IS NULL THEN ? ELSE shown_by_user_id END,`, []any{now, actor}
	}
	args = append(args, row.Version+1, actor, now, key.WorkspaceID, key.PageID, collection, row.ID)
	if _, err := tx.ExecContext(ctx, `UPDATE artifact_data_documents SET `+set+`version=?,updated_by=?,updated_at=? WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, args...); err != nil {
		return row, err
	}
	return rowTx(ctx, tx, key, collection, row.ID)
}

// ownerInPersonTx: the owner of the artifact makes this change, signed in.
func (s *DataStore) ownerInPersonTx(ctx context.Context, tx *sql.Tx, key VersionKey, actor string) (owner bool, err error) {
	if s.opts.SignedIn {
		err = tx.QueryRowContext(ctx, `SELECT owner_user_id=? FROM pages WHERE workspace_id=? AND id=?`, actor, key.WorkspaceID, key.PageID).Scan(&owner)
	}
	return owner, err
}

// EntryPhotoFile finds one copy of a photo by its digest, in that row only.
func (s *DataStore) EntryPhotoFile(ctx context.Context, key VersionKey, collection, document, sha string, auth VersionAuthorize) (file AttachedFile, err error) {
	if !dataIdentifier.MatchString(collection) || !dataIdentifier.MatchString(document) {
		return file, ErrVersionNotFound
	}
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, _ string) error {
		photos, err := entryPhotosTx(ctx, tx, key, collection, document)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(photos[document], func(p EntryPhoto) bool { return p.SHA256 == sha || p.SmallSHA256 == sha })
		if i < 0 {
			return ErrVersionNotFound
		}
		file = photoFile(sha, photos[document][i].MediaType, 0)
		return tx.QueryRowContext(ctx, `SELECT size_bytes FROM artifact_file_blobs WHERE workspace_id=? AND page_id=? AND sha256=?`, key.WorkspaceID, key.PageID, sha).Scan(&file.Size)
	})
	return file, err
}
