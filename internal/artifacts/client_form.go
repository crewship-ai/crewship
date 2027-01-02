package artifacts

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * Clients read an entry as the team has it, or, once somebody else than the
 * owner has changed it, the form the owner approved last
 * (artifact_entry_approved). That form is kept right before the first change
 * that has to wait, and ends when the owner shows or hides the entry.
 *
 * The rows of a chart or a number belong together: once one of them waits,
 * each later write to them waits too, and the owner decides about all at once.
 */

// hold says which rows of a write clients get only after the owner.
type hold int

const (
	holdNone  hold = iota // none, unless the set they belong to waits
	holdShown             // those the owner decided about before
	holdAll
)

// setState is what clients see of data the owner decides about as a whole.
type setState struct{ hidden, waits, shown, kept bool }

func (s setState) blocked() bool { return s.hidden || s.waits }

// setsTx finds the collections, or that one, which the version approved for
// clients draws as a whole and which were ever held back from them. What the
// owner hid, or what waited before that version, stays a set in every version.
func setsTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection string) (map[string]setState, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.name,c.hidden_from_clients,c.waits_as_whole,COALESCE(MAX(d.awaits_show=1 AND d.client_state IS NOT 'hidden'),0),COALESCE(MAX(d.shown_at IS NOT NULL),0)
		FROM artifact_data_collections c LEFT JOIN artifact_data_documents d ON d.workspace_id=c.workspace_id AND d.page_id=c.page_id AND d.collection=c.name
		WHERE c.workspace_id=?1 AND c.page_id=?2 AND (?3='' OR c.name=?3) GROUP BY c.name`, key.WorkspaceID, key.PageID, collection)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sets := map[string]setState{}
	for rows.Next() {
		var name string
		var s setState
		if err := rows.Scan(&name, &s.hidden, &s.kept, &s.waits, &s.shown); err != nil {
			return nil, err
		}
		if s.blocked() || s.shown {
			sets[name] = s
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(sets) == 0 {
		return nil, err
	}
	var version int64
	err = tx.QueryRowContext(ctx, `SELECT version FROM artifact_client_releases WHERE workspace_id=? AND page_id=?`, key.WorkspaceID, key.PageID).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var whole map[string]bool
	if err == nil {
		if whole, err = wholeSetsTx(ctx, tx, key, version); err != nil {
			return nil, err
		}
	}
	for name, s := range sets {
		if !whole[name] && !s.hidden && !(s.kept && s.waits) {
			delete(sets, name)
		}
	}
	return sets, nil
}

// KeepSetsTx remembers what waits as a whole, right before the owner approves
// another version for clients.
func KeepSetsTx(ctx context.Context, tx *sql.Tx, key VersionKey) error {
	sets, err := setsTx(ctx, tx, key, "")
	if err != nil {
		return err
	}
	waiting := []string{}
	for name, s := range sets {
		if s.waits {
			waiting = append(waiting, name)
		}
	}
	list, err := json.Marshal(waiting)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE artifact_data_collections SET waits_as_whole=name IN (SELECT value FROM json_each(?3)) WHERE workspace_id=?1 AND page_id=?2 AND waits_as_whole<>(name IN (SELECT value FROM json_each(?3)))`, key.WorkspaceID, key.PageID, string(list))
	return err
}

// endKeptSetTx forgets that data waited as a whole once none of it waits. Only a
// deleted row ends that one by one; the owner decides about the rest at once.
func endKeptSetTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection string) error {
	_, err := tx.ExecContext(ctx, `UPDATE artifact_data_collections SET waits_as_whole=0 WHERE workspace_id=?1 AND page_id=?2 AND name=?3 AND waits_as_whole
		AND NOT EXISTS (SELECT 1 FROM artifact_data_documents WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND awaits_show=1 AND client_state IS NOT 'hidden')`, key.WorkspaceID, key.PageID, collection)
	return err
}

// wholeSetsTx is wholeSets of a version, none for one without data.
func wholeSetsTx(ctx context.Context, tx *sql.Tx, key VersionKey, version int64) (map[string]bool, error) {
	app, _, err := AppSourceTx(ctx, tx, key, version)
	if errors.Is(err, ErrVersionNotFound) {
		return nil, nil
	}
	return wholeSets(app), err
}

// wholeSets are the collections that a chart or a number of app.json draws and
// no list of cards shows: their rows make sense only together. Cards, or a table
// alone, are read row by row.
func wholeSets(app []byte) map[string]bool {
	whole, listed := map[string]bool{}, map[string]bool{}
	var visit func(any)
	visit = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				visit(item)
			}
		case map[string]any:
			source, _ := v["source"].(map[string]any)
			name, _ := source["collection"].(string)
			switch v["type"] {
			case "chart", "metric":
				whole[name] = true
			case "cards", "gallery":
				listed[name] = true
			}
			for _, item := range v {
				visit(item)
			}
		}
	}
	var root any
	if json.Unmarshal(app, &root) == nil {
		visit(root)
	}
	for name := range listed {
		delete(whole, name)
	}
	return whole
}

// holdRowsTx keeps the next form of those of the rows that clients see from
// them. keep: they go on seeing the form it has now. It returns the rows it
// held.
func holdRowsTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection string, ids []string, onlyShown, keep bool) (map[string]bool, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	const seen = `d.workspace_id=?1 AND d.page_id=?2 AND d.collection=?3 AND d.id IN (SELECT value FROM json_each(?4)) AND d.awaits_show=0 AND (NOT ?5 OR d.shown_at IS NOT NULL)`
	args := []any{key.WorkspaceID, key.PageID, collection, string(list), onlyShown}
	if keep {
		if keep, err = hasClientsTx(ctx, tx, key); err != nil {
			return nil, err
		}
	}
	if keep {
		for _, q := range []string{
			`INSERT INTO artifact_entry_approved(workspace_id,page_id,collection,document_id,value_json,by_agent) SELECT d.workspace_id,d.page_id,d.collection,d.id,d.value_json,d.updated_by LIKE 'agent:%' FROM artifact_data_documents d WHERE ` + seen,
			copyPhotos + `AND p.document_id IN (SELECT d.id FROM artifact_data_documents d WHERE ` + seen + `)`,
		} {
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return nil, err
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `UPDATE artifact_data_documents AS d SET awaits_show=1,client_state='pending',shown_at=NULL,shown_by_user_id=NULL WHERE `+seen+` RETURNING id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		held[id] = true
	}
	return held, rows.Err()
}

// copyPhotos takes photos of the team into the form of clients.
const copyPhotos = `INSERT INTO artifact_entry_approved_photos(workspace_id,page_id,collection,document_id,position,sha256,width,height,small_sha256,small_width,small_height,media_type,alt)
	SELECT p.workspace_id,p.page_id,p.collection,p.document_id,p.position,p.sha256,p.width,p.height,p.small_sha256,p.small_width,p.small_height,p.media_type,p.alt FROM artifact_entry_photos p WHERE p.workspace_id=?1 AND p.page_id=?2 AND p.collection=?3 `

// showPartTx lets clients see p, which the team has got just now, and nothing
// else of an entry that waits. When they then see all of it, it waits no more.
func showPartTx(ctx context.Context, tx *sql.Tx, key VersionKey, p Proposal, owner, now string) error {
	at := []any{key.WorkspaceID, key.PageID, p.Collection, p.Document}
	text := p.Kind == ProposalText
	if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_entry_approved(workspace_id,page_id,collection,document_id,value_json,by_agent) VALUES(?1,?2,?3,?4,?5,1)
		ON CONFLICT DO UPDATE SET value_json=excluded.value_json,by_agent=1 WHERE ?6`, append(at, string(p.Value), text)...); err != nil {
		return err
	}
	if !text {
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_approved_photos WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND document_id=?4 AND sha256=?5`, append(at, p.Photo.SHA256)...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, copyPhotos+`AND p.document_id=?4 AND p.sha256=?5`, append(at, p.Photo.SHA256)...); err != nil {
			return err
		}
	}
	const photos = `SELECT position,sha256,alt FROM %s WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND document_id=?4`
	_, err := tx.ExecContext(ctx, `UPDATE artifact_data_documents SET awaits_show=0,client_state=NULL,shown_at=?5,shown_by_user_id=?6 WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND id=?4
		AND value_json=(SELECT value_json FROM artifact_entry_approved WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND document_id=?4)
		AND NOT EXISTS (`+fmt.Sprintf(photos, "artifact_entry_photos")+` EXCEPT `+fmt.Sprintf(photos, "artifact_entry_approved_photos")+`)`, append(at, now, owner)...)
	return err
}

// WaitingSet is the data of a chart that waits for the owner or is hidden.
type WaitingSet struct {
	// Digest names the data as it was read.
	Digest string
	// Waiting rows are not, or not as they are now, with clients.
	Waiting int
	Hidden  bool
	// Earlier: clients see the data as the owner approved it last.
	Earlier bool
	// Refresh is running or failed when the latest producer run is, or stalled,
	// which counts as failed; its data may be incomplete.
	Refresh string
}

func setDigest(documents []DataDocument) string {
	sum := sha256.New()
	for _, d := range documents {
		fmt.Fprintf(sum, "%s:%d\n", d.ID, d.Version)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// waitingSetTx describes the rows, all of the collection, when they wait as a whole.
func (s *DataStore) waitingSetTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection string, documents []DataDocument) (*WaitingSet, error) {
	sets, err := setsTx(ctx, tx, key, collection)
	if err != nil || !sets[collection].blocked() {
		return nil, err
	}
	out := &WaitingSet{Digest: setDigest(documents), Hidden: sets[collection].hidden}
	for _, d := range documents {
		if d.Show == ShowWaits && !d.KeptHidden {
			out.Waiting++
		}
		out.Earlier = out.Earlier || d.Earlier || d.Show != ShowWaits
	}
	out.Refresh, err = s.refreshTx(ctx, tx, key, collection)
	return out, err
}

func (s *DataStore) refreshTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection string) (state string, err error) {
	var started string
	err = tx.QueryRowContext(ctx, `SELECT state,started_at FROM artifact_data_runs WHERE workspace_id=? AND page_id=? AND collection=? ORDER BY state='running' DESC,started_at DESC,rowid DESC LIMIT 1`, key.WorkspaceID, key.PageID, collection).Scan(&state, &started)
	if errors.Is(err, sql.ErrNoRows) || state == "succeeded" {
		return "", nil
	}
	// Nobody ends the run of a producer that crashed, so it must not block for good.
	if at, bad := time.Parse(time.RFC3339Nano, started); state == "running" && (bad != nil || time.Since(at) > s.StalledAfter()) { // tsformat:allow: Parse a stored timestamp for its age; this does not format a SQL value.
		state = "failed"
	}
	return state, err
}

// ChartRefreshingTx says whether a producer is writing the data of a chart that
// clients would start to see with version. What a chart of the version seen
// shows, 0 for none, they get already.
func (s *DataStore) ChartRefreshingTx(ctx context.Context, tx *sql.Tx, key VersionKey, version, seen int64) (bool, error) {
	whole, err := wholeSetsTx(ctx, tx, key, version)
	if err != nil {
		return false, err
	}
	var known map[string]bool
	if seen > 0 {
		if known, err = wholeSetsTx(ctx, tx, key, seen); err != nil {
			return false, err
		}
	}
	for collection := range whole {
		if known[collection] {
			continue
		}
		if state, err := s.refreshTx(ctx, tx, key, collection); err != nil || state == "running" {
			return err == nil, err
		}
	}
	return false, nil
}

// ChartIncompleteTx says whether clients see, with version, the data of a chart
// whose last refresh did not finish.
func (s *DataStore) ChartIncompleteTx(ctx context.Context, tx *sql.Tx, key VersionKey, version int64) (bool, error) {
	whole, err := wholeSetsTx(ctx, tx, key, version)
	if err != nil {
		return false, err
	}
	for collection := range whole {
		sets, err := setsTx(ctx, tx, key, collection)
		if err != nil {
			return false, err
		}
		if sets[collection].blocked() {
			continue // they see what the owner approved, or nothing
		}
		if state, err := s.refreshTx(ctx, tx, key, collection); err != nil || state == "failed" {
			return err == nil, err
		}
	}
	return false, nil
}

// ErrEntryInSet: the row belongs to data the owner decides about as a whole.
var ErrEntryInSet = errors.New("the entry is part of data that is shown as a whole")

// ShowSet lets clients see all data of a chart as the owner, whom auth names,
// read it, or hides all of it. digest is from that read. audit runs only with
// a change.
func (s *DataStore) ShowSet(ctx context.Context, key VersionKey, collection, digest string, shown bool, auth VersionAuthorize, audit func(ctx context.Context, tx *sql.Tx, actor string, rows int64) error) error {
	if !dataIdentifier.MatchString(collection) {
		return ErrDataInvalid
	}
	return s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		sets, err := setsTx(ctx, tx, key, collection)
		if err != nil {
			return err
		}
		set, ok := sets[collection]
		if !ok {
			return ErrVersionNotFound
		}
		if set.hidden && !shown {
			return nil
		}
		at := []any{key.WorkspaceID, key.PageID, collection}
		const of = ` WHERE workspace_id=?1 AND page_id=?2 AND collection=?3`
		// A row the owner hid by itself stays hidden whatever happens to the set,
		// so the rows of a hidden set only wait.
		q := `UPDATE artifact_data_documents SET awaits_show=1,client_state='pending',shown_at=NULL,shown_by_user_id=NULL` + of
		if shown {
			if err := s.checkSetTx(ctx, tx, key, collection, digest); err != nil {
				return err
			}
			q = `UPDATE artifact_data_documents SET awaits_show=0,client_state=NULL,shown_at=?4,shown_by_user_id=?5` + of + ` AND awaits_show=1`
			at = append(at, tsformat.Format(time.Now().UTC()), actor)
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_approved`+of, at...); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, q+` AND client_state IS NOT 'hidden'`, at...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE artifact_data_collections SET hidden_from_clients=?,waits_as_whole=0 WHERE workspace_id=? AND page_id=? AND name=?`, !shown, key.WorkspaceID, key.PageID, collection); err != nil {
			return err
		}
		if n == 0 && set.hidden == !shown {
			return nil
		}
		return audit(ctx, tx, actor, n)
	})
}

// checkSetTx: the data is what the owner read, and no producer is writing it.
func (s *DataStore) checkSetTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection, digest string) error {
	if refresh, err := s.refreshTx(ctx, tx, key, collection); err != nil {
		return err
	} else if refresh == "running" {
		return ErrDataRefreshing
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,version FROM artifact_data_documents WHERE workspace_id=? AND page_id=? AND collection=? ORDER BY id`, key.WorkspaceID, key.PageID, collection)
	if err != nil {
		return err
	}
	defer rows.Close()
	var now []DataDocument
	for rows.Next() {
		var d DataDocument
		if err := rows.Scan(&d.ID, &d.Version); err != nil {
			return err
		}
		now = append(now, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if setDigest(now) != digest {
		return ErrDataConflict
	}
	return nil
}
