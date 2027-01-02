package chataudience

import (
	"context"
	"database/sql"
	"encoding/json"
)

// JournalRelease decides about journal entries right before they leave the
// server. What was allowed when a page or a batch was read may not be any more:
// a role can be lost between two entries of a stream.
//
// It keeps its statements prepared, because SQLite needs longer to prepare them
// than to answer and a stream asks about every entry. Close it after use.
type JournalRelease struct {
	db       *sql.DB
	prepared map[string]*sql.Stmt
}

func NewJournalRelease(db *sql.DB) *JournalRelease {
	return &JournalRelease{db: db, prepared: map[string]*sql.Stmt{}}
}

func (j *JournalRelease) Close() {
	for _, stmt := range j.prepared {
		_ = stmt.Close()
	}
}

// Read returns the entries the person may read now, each with whether its text
// may go along (see journal.WithholdText), after recording the ones that only
// their role opens, by chat.
//
// These are separate statements because SQLite limits how many subqueries one
// may hold. The role is decided first and again when the record is written, so
// a change in between hands out nothing.
func (j *JournalRelease) Read(ctx context.Context, workspace, user string, surface Surface, ids []string) (map[string]bool, error) {
	readable := map[string]bool{}
	if len(ids) == 0 {
		return readable, nil
	}
	allowed, err := j.where(ctx, workspace, ids, DecisionJournalReadSQL, DecisionJournalReadArgs(user))
	if err != nil {
		return nil, err
	}
	withheld, err := j.where(ctx, workspace, ids, JournalTextWithheldSQL, JournalTextWithheldArgs(user))
	if err != nil {
		return nil, err
	}
	own, err := j.where(ctx, workspace, ids, personally(DecisionJournalReadSQL), DecisionJournalReadArgs(user))
	if err != nil {
		return nil, err
	}
	// Text left out of the answer was not read. A person who gets it only through
	// the role reads the chat, although the entry itself is open.
	foreignText, err := j.where(ctx, workspace, ids, personally(partTextWithheldSQL), JournalTextWithheldArgs(user))
	if err != nil {
		return nil, err
	}
	var foreign []string
	for id := range allowed {
		readable[id] = !withheld[id]
		if !own[id] || (foreignText[id] && !withheld[id]) {
			foreign = append(foreign, id)
		}
	}
	if len(foreign) == 0 {
		return readable, nil
	}
	targets, err := j.sourceChats(ctx, workspace, foreign)
	if err != nil {
		return nil, err
	}
	if err := recordOversight(ctx, j.db, workspace, user, "allowed", surface, targets); err != nil {
		return nil, err
	}
	return readable, nil
}

const wantedEntriesSQL = ` FROM json_each(?) wanted CROSS JOIN journal_entries ON journal_entries.id=wanted.value WHERE journal_entries.workspace_id=?`

func (j *JournalRelease) query(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	stmt := j.prepared[statement]
	if stmt == nil {
		var err error
		if stmt, err = j.db.PrepareContext(ctx, statement); err != nil {
			return nil, err
		}
		j.prepared[statement] = stmt
	}
	return stmt.QueryContext(ctx, args...)
}

func (j *JournalRelease) where(ctx context.Context, workspace string, ids []string, rule string, args []any) (map[string]bool, error) {
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := j.query(ctx, `SELECT journal_entries.id`+wantedEntriesSQL+` AND (`+rule+`)`, append([]any{string(raw), workspace}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
