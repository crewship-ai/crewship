package artifacts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * What an agent proposes for an entry waits beside the data of the App
 * (artifact_entry_proposals), one proposal for the text and one for each
 * photo. The owner decides about each: the team gets it, clients get it too,
 * or it is discarded. Until then the data has nothing of it, so no reader of
 * the data needs a rule for it.
 *
 * Clients see an entry as the team has it, or the form approved last (see
 * client_form.go). A decision that would show them more than the one proposal,
 * such as an entry the owner hid, or take from them what they see, is refused.
 */

const (
	ProposalText  = "text"
	ProposalPhoto = "photo"

	// Limits of what waits in one artifact.
	MaxProposals     = 200
	MaxProposalBytes = 1 << 20
)

// Proposal is one thing the owner of an artifact decides about. Its content
// never changes: other content is another proposal with an ID of its own.
type Proposal struct {
	ID, Collection, Document, Kind string
	// Value is the text, or for a photo the row it makes when there is none.
	Value json.RawMessage
	Photo EntryPhoto
	// By made it. What is erased or deleted since is empty.
	By         Proposer
	ProposedAt string
	// Stale: somebody changed the text of the entry since.
	Stale bool
	// CanAccept and CanShow say which decisions are open now, besides discarding.
	CanAccept, CanShow bool

	version int64
	base    string // digest of the text it replaces, empty for none
}

var (
	ErrProposalsFull = errors.New("too much waits for the owner already")
	// ErrProposalShowsMore: clients would also see what only the team has.
	ErrProposalShowsMore = errors.New("clients would see more of the entry than this")
	// ErrProposalHides: clients would no longer see the entry.
	ErrProposalHides = errors.New("clients see the entry and would lose it")
	// ErrProposalNoPlace: the version people see no longer has the collection.
	ErrProposalNoPlace = errors.New("the artifact no longer has the collection")
	// ErrProposalNoClients: the artifact was never approved for clients.
	ErrProposalNoClients = errors.New("the artifact has no clients")
)

const proposalColumns = `id,collection,document_id,kind,version,value_json,COALESCE(base_sha256,''),COALESCE(sha256,''),width,height,COALESCE(small_sha256,''),small_width,small_height,COALESCE(media_type,''),alt,COALESCE(agent_id,''),run_id,COALESCE(chat_id,''),COALESCE(human_user_id,''),proposed_at`

func scanProposals(rows *sql.Rows, err error) ([]Proposal, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Proposal
	for rows.Next() {
		var p Proposal
		var value string
		if err := rows.Scan(&p.ID, &p.Collection, &p.Document, &p.Kind, &p.version, &value, &p.base, &p.Photo.SHA256, &p.Photo.Width, &p.Photo.Height, &p.Photo.SmallSHA256, &p.Photo.SmallWidth, &p.Photo.SmallHeight,
			&p.Photo.MediaType, &p.Photo.Alt, &p.By.AgentID, &p.By.RunID, &p.By.ChatID, &p.By.HumanUserID, &p.ProposedAt); err != nil {
			return nil, err
		}
		p.Value = json.RawMessage(value)
		out = append(out, p)
	}
	return out, rows.Err()
}

// entryState is one entry as its agent knows it: the row and, over it, what
// this agent proposed in this chat.
type entryState struct {
	row    *DataDocument
	text   *Proposal
	photos []Proposal
	// others: the text that waits comes from another agent or chat.
	others bool
}

func entryStateTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document string, by Proposer) (at entryState, err error) {
	row, err := rowTx(ctx, tx, key, collection, document)
	if err == nil {
		at.row = &row
	} else if !errors.Is(err, ErrVersionNotFound) {
		return at, err
	}
	all, err := scanProposals(tx.QueryContext(ctx, `SELECT `+proposalColumns+` FROM artifact_entry_proposals WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=? ORDER BY rowid`, key.WorkspaceID, key.PageID, collection, document))
	for i, p := range all {
		own := p.By.AgentID == by.AgentID && p.By.ChatID == by.ChatID
		switch {
		case !own:
			at.others = at.others || p.Kind == ProposalText
		case p.Kind == ProposalText:
			at.text = &all[i]
		default:
			at.photos = append(at.photos, p)
		}
	}
	return at, err
}

func (at entryState) exists() bool { return at.row != nil || at.text != nil || len(at.photos) > 0 }

// version is what the agent names to change the entry.
func (at entryState) version() (v int64) {
	if at.row != nil {
		v = at.row.Version
	}
	if at.text != nil {
		v = max(v, at.text.version)
	}
	for _, p := range at.photos {
		v = max(v, p.version)
	}
	return v
}

func (at entryState) value() json.RawMessage {
	switch {
	case at.text != nil:
		return at.text.Value
	case at.row != nil:
		return at.row.Value
	}
	return nil
}

func (at entryState) existsError() error {
	out := &EntryExistsError{Version: at.version(), Value: at.value(), Photos: len(at.photos)}
	if out.Value == nil {
		out.Value = json.RawMessage(`{}`)
	}
	if at.row != nil {
		out.Photos += len(at.row.Photos)
		out.Waits, out.UpdatedBy = at.text == nil && at.row.Show == ShowWaits, at.row.UpdatedBy
	}
	return out
}

// photoChanges compares the photos an entry is to have with those of the row
// and those that wait. kept counts photos of the row that are left out.
func (at entryState) photoChanges(want []EntryPhoto, day json.RawMessage) (add, drop []Proposal, kept int) {
	in := func(photos []EntryPhoto, p EntryPhoto) bool { return slices.ContainsFunc(photos, p.same) }
	var has []EntryPhoto
	if at.row != nil {
		for _, p := range at.row.Photos {
			// Another description of a photo proposes to replace it.
			if !slices.ContainsFunc(want, func(q EntryPhoto) bool { return q.SHA256 == p.SHA256 }) {
				kept++
			}
			has = append(has, p)
		}
	}
	for _, p := range at.photos {
		if in(want, p.Photo) {
			has = append(has, p.Photo)
		} else {
			drop = append(drop, p)
		}
	}
	for _, p := range want {
		if !in(has, p) {
			has = append(has, p)
			add = append(add, Proposal{Kind: ProposalPhoto, Value: day, Photo: p})
		}
	}
	return add, drop, kept
}

// replaceProposals stores add before it removes drop, so that bytes both have
// are not given up in between.
func replaceProposals(ctx context.Context, tx *sql.Tx, key VersionKey, entry Entry, by Proposer, version int64, add, drop []Proposal) error {
	drops := make([]string, len(drop))
	for i, p := range drop {
		drops[i] = p.ID
	}
	gone, err := json.Marshal(drops)
	if err != nil {
		return err
	}
	// One text at a time waits for an entry.
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_proposals WHERE kind='text' AND id IN (SELECT value FROM json_each(?))`, string(gone)); err != nil {
		return err
	}
	now := tsformat.Format(time.Now().UTC())
	for _, p := range add {
		if err := CheckStorageHeadroom(ctx, tx, int64(len(p.Value))+p.Photo.Size+p.Photo.SmallSize); err != nil {
			return err
		}
		if p.Kind == ProposalPhoto {
			if err := keepPhotoCopies(ctx, tx, key, p.Photo); err != nil {
				return err
			}
		}
		text := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,base_sha256,sha256,width,height,small_sha256,small_width,small_height,media_type,alt,agent_id,run_id,chat_id,human_user_id,proposed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			"aep_"+strings.ToLower(rand.Text()), key.WorkspaceID, key.PageID, entry.Collection, entry.ID, p.Kind, version, string(p.Value), text(p.base), text(p.Photo.SHA256), p.Photo.Width, p.Photo.Height, text(p.Photo.SmallSHA256), p.Photo.SmallWidth, p.Photo.SmallHeight, text(p.Photo.MediaType), p.Photo.Alt,
			by.AgentID, by.RunID, by.ChatID, by.HumanUserID, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_proposals WHERE id IN (SELECT value FROM json_each(?))`, string(gone)); err != nil {
		return err
	}
	var count, size, photos int
	if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(length(CAST(value_json AS BLOB))),0) FROM artifact_entry_proposals WHERE workspace_id=? AND page_id=?`, key.WorkspaceID, key.PageID).Scan(&count, &size); err != nil {
		return err
	}
	if len(add) > 0 && (count > MaxProposals || size > MaxProposalBytes) {
		return ErrProposalsFull
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT sha256 FROM artifact_entry_proposals WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND document_id=?4 AND kind='photo'
		UNION SELECT sha256 FROM artifact_entry_photos WHERE workspace_id=?1 AND page_id=?2 AND collection=?3 AND document_id=?4)`, key.WorkspaceID, key.PageID, entry.Collection, entry.ID).Scan(&photos); err != nil {
		return err
	}
	if len(add) > 0 && photos > MaxEntryPhotos {
		return ErrEntryPhotosFull
	}
	return nil
}

func valueDigest(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

// putRow writes a row in the name of actor and gives it at least the version
// its agent knows it by. row is nil for a new one.
func putRow(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document string, row *DataDocument, value json.RawMessage, actor string, version int64) error {
	var at int64
	if row != nil {
		at = row.Version
	}
	if _, err := writeDataRows(ctx, tx, key, collection, []DataWrite{{ID: document, IfVersion: at, Value: value}}, actor, holdNone); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE artifact_data_documents SET version=max(version,?) WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, version, key.WorkspaceID, key.PageID, collection, document)
	return err
}

func hasClientsTx(ctx context.Context, tx *sql.Tx, key VersionKey) (has bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_client_releases WHERE workspace_id=? AND page_id=?)`, key.WorkspaceID, key.PageID).Scan(&has)
	return has, err
}

// judge fills in which decisions are open for p over row. clients: the
// artifact was approved for clients at least once. set: the data it belongs to
// waits as a whole. The errors say why not.
func (p *Proposal) judge(row *DataDocument, clients, set bool) (accept, show error) {
	p.Stale = p.Kind == ProposalText && (row == nil) != (p.base == "") || p.Kind == ProposalText && row != nil && valueDigest(row.Value) != p.base
	seen := row != nil && row.Show != ShowWaits
	switch {
	case p.Stale:
		accept, show = ErrDataConflict, ErrDataConflict
	default:
		if clients && seen {
			accept = ErrProposalHides
		}
		if !clients {
			show = ErrProposalNoClients
		} else if set || row != nil && !seen && !row.pending {
			show = ErrProposalShowsMore
		}
	}
	p.CanAccept, p.CanShow = accept == nil, show == nil
	return accept, show
}

// NothingProposed says that the person auth names owns the artifact and that no
// proposal waits in it. It takes no writer lock, so auth must have nothing to
// record.
func (s *DataStore) NothingProposed(ctx context.Context, key VersionKey, auth VersionAuthorize) (none bool, err error) {
	if s == nil || s.db == nil || !s.opts.Enabled {
		return false, ErrDisabled
	}
	err = NewVersionStore(s.db, VersionOptions{Enabled: true}).snapshotTransaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(owner_user_id,'')=?1 AND COALESCE(owner_crew_id,'')='' AND NOT EXISTS(SELECT 1 FROM artifact_entry_proposals WHERE workspace_id=?2 AND page_id=?3) FROM pages WHERE workspace_id=?2 AND id=?3`, actor, key.WorkspaceID, key.PageID).Scan(&none)
	})
	return none && err == nil, err
}

// Proposals lists what waits in the artifact for the person auth names: all of
// it for its owner, for anybody else what came from their own messages.
func (s *DataStore) Proposals(ctx context.Context, key VersionKey, auth VersionAuthorize) (out []Proposal, owner bool, err error) {
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		out, owner, err = proposalsTx(ctx, tx, key, actor, "")
		if err != nil || len(out) == 0 {
			return err
		}
		clients, err := hasClientsTx(ctx, tx, key)
		if err != nil {
			return err
		}
		rows, err := proposedRowsTx(ctx, tx, key)
		if err != nil {
			return err
		}
		sets, err := setsTx(ctx, tx, key, "")
		if err != nil {
			return err
		}
		for i := range out {
			p := &out[i]
			_, _ = p.judge(rows[[2]string{p.Collection, p.Document}], clients, sets[p.Collection].blocked())
		}
		return nil
	})
	return out, owner, err
}

// proposedRowsTx reads the rows that something waits for, as far as judge looks
// at them, by collection and ID.
func proposedRowsTx(ctx context.Context, tx *sql.Tx, key VersionKey) (map[[2]string]*DataDocument, error) {
	rows, err := tx.QueryContext(ctx, `SELECT collection,id,value_json,awaits_show,client_state IS 'pending' FROM artifact_data_documents WHERE workspace_id=?1 AND page_id=?2
		AND (collection,id) IN (SELECT collection,document_id FROM artifact_entry_proposals WHERE workspace_id=?1 AND page_id=?2)`, key.WorkspaceID, key.PageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]*DataDocument{}
	for rows.Next() {
		var collection, value string
		var waits bool
		d := &DataDocument{Show: ShowShown}
		if err := rows.Scan(&collection, &d.ID, &value, &waits, &d.pending); err != nil {
			return nil, err
		}
		if d.Value = json.RawMessage(value); waits {
			d.Show = ShowWaits
		}
		out[[2]string{collection, d.ID}] = d
	}
	return out, rows.Err()
}

// proposalsTx reads what actor may see, or the one with id.
func proposalsTx(ctx context.Context, tx *sql.Tx, key VersionKey, actor, id string) (out []Proposal, owner bool, err error) {
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(owner_user_id,'')=? AND COALESCE(owner_crew_id,'')='' FROM pages WHERE workspace_id=? AND id=?`, actor, key.WorkspaceID, key.PageID).Scan(&owner); err != nil {
		return nil, false, err
	}
	out, err = scanProposals(tx.QueryContext(ctx, `SELECT `+proposalColumns+` FROM artifact_entry_proposals WHERE workspace_id=?1 AND page_id=?2 AND (?3 OR human_user_id=?4) AND (?5='' OR id=?5) ORDER BY collection,document_id DESC,kind DESC,rowid`, key.WorkspaceID, key.PageID, owner, actor, id))
	return out, owner, err
}

func maybeRowTx(ctx context.Context, tx *sql.Tx, key VersionKey, collection, document string) (*DataDocument, error) {
	row, err := rowTx(ctx, tx, key, collection, document)
	if errors.Is(err, ErrVersionNotFound) {
		return nil, nil
	}
	return &row, err
}

// ProposalPhotoFile finds one copy of the photo of a proposal, for those who
// may see the proposal.
func (s *DataStore) ProposalPhotoFile(ctx context.Context, key VersionKey, id, sha string, auth VersionAuthorize) (file AttachedFile, err error) {
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		found, _, err := proposalsTx(ctx, tx, key, actor, id)
		if err != nil {
			return err
		}
		if id == "" || len(found) != 1 || found[0].Kind != ProposalPhoto || sha != found[0].Photo.SHA256 && sha != found[0].Photo.SmallSHA256 {
			return ErrVersionNotFound
		}
		file = photoFile(sha, found[0].Photo.MediaType, 0)
		return tx.QueryRowContext(ctx, `SELECT size_bytes FROM artifact_file_blobs WHERE workspace_id=? AND page_id=? AND sha256=?`, key.WorkspaceID, key.PageID, sha).Scan(&file.Size)
	})
	return file, err
}

// Decision is what the owner does with a proposal.
type Decision string

const (
	// DecisionAccept gives it to the team; clients see no more and no less.
	DecisionAccept Decision = "accept"
	// DecisionShow gives it to the team and to clients.
	DecisionShow    Decision = "show"
	DecisionDiscard Decision = "discard"
)

// Decide carries out the decision of the owner, whom auth names, about one
// proposal. audit shares the transaction.
func (s *DataStore) Decide(ctx context.Context, key VersionKey, id string, decision Decision, auth VersionAuthorize, audit func(ctx context.Context, tx *sql.Tx, actor string, p Proposal) error) error {
	return s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		found, owner, err := proposalsTx(ctx, tx, key, actor, id)
		if err != nil {
			return err
		}
		if id == "" || !owner || len(found) != 1 {
			return ErrVersionNotFound
		}
		p := found[0]
		switch decision {
		case DecisionDiscard:
		case DecisionAccept, DecisionShow:
			_, collections, err := AppSourceTx(ctx, tx, key, 0)
			if err != nil {
				return err
			}
			if !slices.Contains(collections, p.Collection) {
				return ErrProposalNoPlace
			}
			if err := acceptProposal(ctx, tx, key, p, decision == DecisionShow, actor); err != nil {
				return err
			}
		default:
			return ErrDataInvalid
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_proposals WHERE id=?`, p.ID); err != nil {
			return err
		}
		return audit(ctx, tx, actor, p)
	})
}

// acceptProposal puts p into the data. The agent stays the author of its text;
// a photo does not change who wrote the entry.
func acceptProposal(ctx context.Context, tx *sql.Tx, key VersionKey, p Proposal, show bool, owner string) error {
	row, err := maybeRowTx(ctx, tx, key, p.Collection, p.Document)
	if err != nil {
		return err
	}
	clients, err := hasClientsTx(ctx, tx, key)
	if err != nil {
		return err
	}
	sets, err := setsTx(ctx, tx, key, p.Collection)
	if err != nil {
		return err
	}
	cannotAccept, cannotShow := p.judge(row, clients, sets[p.Collection].blocked())
	if show && cannotShow != nil {
		return cannotShow
	}
	if !show && cannotAccept != nil {
		return cannotAccept
	}
	author := p.By.actor()
	if p.By.AgentID == "" {
		author = "erased"
	}
	now := tsformat.Format(time.Now().UTC())
	if p.Kind == ProposalText || row == nil {
		if err := putRow(ctx, tx, key, p.Collection, p.Document, row, p.Value, author, p.version); err != nil {
			return err
		}
	} else if row.Version >= MaxDataVersion {
		return ErrDataQuota
	} else if _, err := tx.ExecContext(ctx, `UPDATE artifact_data_documents SET version=max(version+1,?),updated_at=? WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, p.version, now, key.WorkspaceID, key.PageID, p.Collection, p.Document); err != nil {
		return err
	}
	if p.Kind == ProposalPhoto {
		if row == nil {
			// The text that still waits was proposed for this entry.
			if _, err := tx.ExecContext(ctx, `UPDATE artifact_entry_proposals SET base_sha256=? WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=? AND kind='text' AND base_sha256 IS NULL`, valueDigest(p.Value), key.WorkspaceID, key.PageID, p.Collection, p.Document); err != nil {
				return err
			}
		}
		if err := addProposedPhoto(ctx, tx, key, p, author); err != nil {
			return err
		}
	}
	switch {
	case show && row != nil && row.Show == ShowWaits:
		err = showPartTx(ctx, tx, key, p, owner, now)
	case show:
		_, err = tx.ExecContext(ctx, `UPDATE artifact_data_documents SET awaits_show=0,client_state=NULL,shown_at=?,shown_by_user_id=? WHERE workspace_id=? AND page_id=? AND collection=? AND id=?`, now, owner, key.WorkspaceID, key.PageID, p.Collection, p.Document)
	case row == nil || row.Show != ShowWaits:
		_, err = tx.ExecContext(ctx, `UPDATE artifact_data_documents SET awaits_show=1,client_state='pending',shown_at=NULL,shown_by_user_id=NULL WHERE awaits_show=0 AND workspace_id=? AND page_id=? AND collection=? AND id=?`, key.WorkspaceID, key.PageID, p.Collection, p.Document)
	}
	return err
}

// acceptTeamPhotos lets in the photos of an entry when nobody outside the team
// can see it.
func acceptTeamPhotos(ctx context.Context, tx *sql.Tx, key VersionKey, photos []Proposal) error {
	if clients, err := hasClientsTx(ctx, tx, key); err != nil || clients {
		return err
	}
	for _, p := range photos {
		if err := acceptProposal(ctx, tx, key, p, false, ""); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_proposals WHERE id=?`, p.ID); err != nil {
			return err
		}
	}
	return nil
}

// addProposedPhoto puts the photo behind those of the row, or in the place of
// the same photo with another description.
func addProposedPhoto(ctx context.Context, tx *sql.Tx, key VersionKey, p Proposal, author string) error {
	photos, err := entryPhotosTx(ctx, tx, key, p.Collection, p.Document)
	if err != nil {
		return err
	}
	var position, end int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position)+1,0) FROM artifact_entry_photos WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=?`, key.WorkspaceID, key.PageID, p.Collection, p.Document).Scan(&end); err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT position FROM artifact_entry_photos WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=? AND sha256=? ORDER BY position LIMIT 1`, key.WorkspaceID, key.PageID, p.Collection, p.Document, p.Photo.SHA256).Scan(&position)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if position = end; len(photos[p.Document]) >= MaxEntryPhotos {
			return ErrEntryPhotosFull
		}
	case err != nil:
		return err
	default:
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_entry_photos WHERE workspace_id=? AND page_id=? AND collection=? AND document_id=? AND position=?`, key.WorkspaceID, key.PageID, p.Collection, p.Document, position); err != nil {
			return err
		}
	}
	return insertEntryPhoto(ctx, tx, key, p.Collection, p.Document, author, position, p.Photo)
}
