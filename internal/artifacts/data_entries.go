package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Entry is one row an agent writes for one day; ID is that day, so the same
// day is always the same row.
type Entry struct {
	Collection string
	ID         string
	Value      json.RawMessage
	// Day is the row without its text: what a photo makes when it is let in
	// before the text.
	Day json.RawMessage
	// Photos are all photos the entry is to have; nil changes none. Their
	// copies are already in storage.
	Photos *[]EntryPhoto

	// WriteEntry sets the rest for audit.

	// TextWaits and PhotosWait: what this write left for the owner to decide.
	TextWaits  bool
	PhotosWait int
	// Kept photos are left out of Photos, but the team has them already, so
	// only a person removes them.
	Kept int
	// Hidden: the text is in the entry, which clients do not see.
	Hidden bool
}

// Proposer is the run an entry comes from.
type Proposer struct{ AgentID, RunID, ChatID, HumanUserID string }

func (p Proposer) actor() string { return "agent:" + p.AgentID + ":" + p.RunID }

// What WriteEntry did.
const (
	EntryAdded     = "added"
	EntryChanged   = "changed"
	EntryUnchanged = "unchanged"
)

// ErrEntryOfOthers: the row was written, or changed since, by somebody else.
var ErrEntryOfOthers = errors.New("the entry of this day belongs to somebody else")

// EntryExistsError is the caller's own entry of that day with other content.
// It is replaced only by a call that names its version.
type EntryExistsError struct {
	Version int64
	Value   json.RawMessage
	Photos  int
	// Waits: Value is a row that clients don't see. UpdatedBy wrote it last.
	Waits     bool
	UpdatedBy string
}

func (e *EntryExistsError) Error() string {
	return fmt.Sprintf("the entry of this day exists as version %d", e.Version)
}

// WriteEntry adds the entry of one day, or changes one that by wrote last.
// Photos wait for the owner of the artifact, and so does text when Waits says
// so, when the owner has already shown the entry, or when earlier text of it
// waits; what waits is not in the data. read turns app.json into the row.
// ifVersion is zero for a new entry and names the version a change replaces.
// auth, the write and audit share one transaction, and audit runs only with a
// write.
func (s *DataStore) WriteEntry(ctx context.Context, key VersionKey, ifVersion int64, auth VersionAuthorize, by Proposer, read func(app []byte) (Entry, error), audit func(ctx context.Context, tx *sql.Tx, state string, entry Entry) error) (state string, version int64, err error) {
	if ifVersion < 0 || ifVersion >= MaxDataVersion {
		return "", 0, ErrDataInvalid
	}
	err = s.transaction(ctx, key, auth, func(tx *sql.Tx, actor string) error {
		app, collections, err := AppSourceTx(ctx, tx, key, 0)
		if err != nil {
			return err
		}
		entry, err := read(app)
		if err != nil {
			return err
		}
		if !slices.Contains(collections, entry.Collection) {
			return ErrVersionNotFound
		}
		if !dataIdentifier.MatchString(entry.ID) || !validDataObject(entry.Value) || !validDataObject(entry.Day) {
			return ErrDataInvalid
		}
		if len(entry.Value) > MaxDataDocumentBytes {
			return ErrDataQuota
		}
		at, err := entryStateTx(ctx, tx, key, entry.Collection, entry.ID, by)
		if err != nil {
			return err
		}
		if at.others || at.row != nil && !strings.HasPrefix(at.row.UpdatedBy, "agent:"+by.AgentID+":") {
			return ErrEntryOfOthers
		}
		var add, drop []Proposal
		if entry.Photos != nil {
			add, drop, entry.Kept = at.photoChanges(*entry.Photos, entry.Day)
		}
		sameText := at.value() != nil && sameDataValue(at.value(), entry.Value)
		switch {
		case !at.exists() && ifVersion != 0: // the entry to change is gone
			return ErrDataConflict
		case !at.exists():
			state = EntryAdded
		case sameText && len(add)+len(drop) == 0:
			state, version = EntryUnchanged, at.version()
			return nil
		case ifVersion != at.version():
			return at.existsError()
		default:
			state = EntryChanged
		}
		next := at.version() + 1
		if !sameText {
			holds := at.text != nil || at.row != nil && at.row.Show == ShowShown
			if !holds && s.opts.Waits != nil {
				if holds, err = s.opts.Waits(ctx, tx); err != nil {
					return err
				}
			}
			if holds {
				text := Proposal{Kind: ProposalText, Value: entry.Value}
				if at.row != nil {
					text.base = valueDigest(at.row.Value)
				}
				add, entry.TextWaits = append(add, text), true
				if at.text != nil {
					drop = append(drop, *at.text)
				}
			} else if err := putRow(ctx, tx, key, entry.Collection, entry.ID, at.row, entry.Value, actor, next); err != nil {
				return err
			}
		}
		if err := replaceProposals(ctx, tx, key, entry, by, next, add, drop); err != nil {
			return err
		}
		if at, err = entryStateTx(ctx, tx, key, entry.Collection, entry.ID, by); err != nil {
			return err
		}
		if s.opts.TeamPhotos && at.row != nil {
			if err := acceptTeamPhotos(ctx, tx, key, at.photos); err != nil {
				return err
			}
			if at, err = entryStateTx(ctx, tx, key, entry.Collection, entry.ID, by); err != nil {
				return err
			}
		}
		version, entry.PhotosWait = at.version(), len(at.photos)
		entry.TextWaits = at.text != nil
		entry.Hidden = at.row != nil && at.row.Show == ShowWaits
		return audit(ctx, tx, state, entry)
	})
	return state, version, err
}

func sameDataValue(a, b []byte) bool {
	var left, right any
	return json.Unmarshal(a, &left) == nil && json.Unmarshal(b, &right) == nil && reflect.DeepEqual(left, right)
}
