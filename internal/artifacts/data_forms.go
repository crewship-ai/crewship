package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

// maxAppSourceBytes is appkit.MaxBytes; that package imports this one.
const maxAppSourceBytes = 128 << 10

// FormRow is what a form of an App adds to a collection. ID belongs to one
// attempt of one person, so a repeated request finds the row it made before.
type FormRow struct {
	Collection string
	ID         string
	Value      json.RawMessage
}

// AddFormRow adds one row for a form that code version declares in app.json.
// read turns that file into the row; auth decides which versions and collection
// the caller may use. repeated reports that the row was there before, and then
// nothing is written. audit runs only with a write, in the same transaction.
func (s *DataStore) AddFormRow(ctx context.Context, key VersionKey, version int64, auth VersionAuthorize, read func(app []byte, actor string) (FormRow, error), audit func(ctx context.Context, tx *sql.Tx, actor string, row FormRow) error) (id string, repeated bool, err error) {
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		app, collections, err := AppSourceTx(ctx, tx, key, version)
		if err != nil {
			return err
		}
		row, err := read(app, actor)
		if err != nil {
			return err
		}
		if !slices.Contains(collections, row.Collection) {
			return ErrVersionNotFound
		}
		if !dataIdentifier.MatchString(row.ID) || !validDataObject(row.Value) {
			return ErrDataInvalid
		}
		if len(row.Value) > MaxDataDocumentBytes {
			return ErrDataQuota
		}
		id = row.ID
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? AND id=?)`, key.WorkspaceID, key.PageID, row.Collection, row.ID).Scan(&repeated); err != nil || repeated {
			return err
		}
		if _, err := writeDataRows(ctx, tx, key, row.Collection, []DataWrite{{ID: row.ID, Value: row.Value}}, actor, holdNone); err != nil {
			return err
		}
		return audit(ctx, tx, actor, row)
	})
	return id, repeated, err
}

// AppSourceTx reads app.json of one version of an App made of blocks, and the
// collections that version declares. Version 0 is the one people see: the
// shared version, or without one the latest.
func AppSourceTx(ctx context.Context, tx *sql.Tx, key VersionKey, version int64) (app []byte, collections []string, err error) {
	if version == 0 {
		latest, shared, err := versionHead(ctx, tx, key)
		if err != nil {
			return nil, nil, err
		}
		if version = shared; version == 0 {
			version = latest
		}
	}
	var entry sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT json_extract(manifest_json,'$.entry_point') FROM artifact_versions WHERE workspace_id=? AND page_id=? AND version=?`, key.WorkspaceID, key.PageID, version).Scan(&entry); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}
	// An App of its own screens can hold a file of this name; it is not blocks.
	if entry.String != "app.json" {
		return nil, nil, ErrVersionNotFound
	}
	if app, err = versionSourceTx(ctx, tx, key, version, `$.files."app.json".hash`, maxAppSourceBytes); err != nil {
		return nil, nil, err
	}
	collections, err = DashboardCollectionsTx(ctx, tx, key, version)
	return app, collections, err
}

// DeleteRow removes one row for good when it still has version ifVersion.
//
// The data generation of a collection is the sum of its row versions and a
// producer run relies on it only growing, so nothing is deleted during a run.
func (s *DataStore) DeleteRow(ctx context.Context, key VersionKey, collection, id string, ifVersion int64, auth VersionAuthorize, audit func(ctx context.Context, tx *sql.Tx, actor string) error) error {
	if !dataIdentifier.MatchString(collection) || !dataIdentifier.MatchString(id) || ifVersion < 1 || ifVersion > MaxDataVersion {
		return ErrDataInvalid
	}
	return s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		var version int64
		err := tx.QueryRowContext(ctx, `SELECT version FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, key.WorkspaceID, key.PageID, collection, id).Scan(&version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// A row that is gone is one that changed since it was read.
		if version != ifVersion {
			return ErrDataConflict
		}
		var refreshing bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_data_runs WHERE workspace_id=? AND page_id=? AND collection=? AND state='running')`, key.WorkspaceID, key.PageID, collection).Scan(&refreshing); err != nil {
			return err
		}
		if refreshing {
			return ErrDataRefreshing
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, key.WorkspaceID, key.PageID, collection, id); err != nil {
			return err
		}
		if err := endKeptSetTx(ctx, tx, key, collection); err != nil {
			return err
		}
		return audit(ctx, tx, actor)
	})
}
