package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

// TaskCollections are the two collections of a list of tasks.
type TaskCollections struct {
	Tasks string // one row per task
	Done  string // a row {"done":true} under the ID of a task that is done
}

// SetTask records whether a task is done. read finds the collections in the
// app.json of code version; auth decides which versions the caller may use.
// Nothing is written, and audit does not run, when the task was so before.
func (s *DataStore) SetTask(ctx context.Context, key VersionKey, version int64, task string, done bool, auth VersionAuthorize, read func(app []byte) (TaskCollections, error), audit func(ctx context.Context, tx *sql.Tx, actor string) error) (changed bool, err error) {
	if !dataIdentifier.MatchString(task) {
		return false, ErrDataInvalid
	}
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		app, declared, err := AppSourceTx(ctx, tx, key, version)
		if err != nil {
			return err
		}
		names, err := read(app)
		if err != nil {
			return err
		}
		if !slices.Contains(declared, names.Tasks) || !slices.Contains(declared, names.Done) || names.Tasks == names.Done {
			return ErrVersionNotFound
		}
		const row = `SELECT version,value_json FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`
		var at int64
		var raw string
		if err := tx.QueryRowContext(ctx, row, key.WorkspaceID, key.PageID, names.Tasks, task).Scan(&at, &raw); errors.Is(err, sql.ErrNoRows) {
			return ErrVersionNotFound
		} else if err != nil {
			return err
		}
		at, raw = 0, `{}`
		if err := tx.QueryRowContext(ctx, row, key.WorkspaceID, key.PageID, names.Done, task).Scan(&at, &raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var before map[string]any
		if err := json.Unmarshal([]byte(raw), &before); err != nil {
			return ErrDataInvalid
		}
		// Only true counts as done, as in the App.
		if (before["done"] == true) == done {
			return nil
		}
		value, err := json.Marshal(map[string]bool{"done": done})
		if err != nil {
			return err
		}
		if _, err := writeDataRows(ctx, tx, key, names.Done, []DataWrite{{ID: task, IfVersion: at, Value: value}}, actor, holdNone); err != nil {
			return err
		}
		changed = true
		return audit(ctx, tx, actor)
	})
	return changed && err == nil, err
}
