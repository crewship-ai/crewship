package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// The idempotency ledger of agent writes through craftagent lives in
// craft_agent_requests (migration 20261218140802), so a request id never
// applies twice, across a restart too.
const (
	// craftAgentClaimTTL is how long a pending claim answers in_flight. A
	// call whose save was uncertain stays pending until then; the version
	// store's compare and swap still refuses a second apply over a moved head.
	craftAgentClaimTTL = 5 * time.Minute
	// craftAgentRequestRetention bounds the ledger: rows older than this are
	// deleted as new claims come. An agent version older than this is no
	// longer undoable through the tools (Compare still is).
	craftAgentRequestRetention = 7 * 24 * time.Hour
	craftAgentPruneBatch       = 200
	// craftAgentOutcomeMax matches the CHECK on craft_agent_requests.outcome.
	craftAgentOutcomeMax = 60 << 10
)

type craftAgentDBLedger struct {
	m   *craftNativeAgentManager
	now func() time.Time
	// pictures says which files an answer given again may still name.
	pictures *craftRunPictures
}

func (l *craftAgentDBLedger) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *craftAgentDBLedger) Claim(ctx context.Context, b craftagent.Binding, id, hash string) (*craftagent.Outcome, error) {
	tx, err := l.m.writer(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := l.clock()
	if _, err = tx.ExecContext(ctx, `DELETE FROM craft_agent_requests WHERE rowid IN (
		SELECT rowid FROM craft_agent_requests WHERE created_at < ? LIMIT ?)`, now.Add(-craftAgentRequestRetention).Unix(), craftAgentPruneBatch); err != nil {
		return nil, err
	}
	var (
		prevHash, state string
		until           int64
		outcome         sql.NullString
	)
	err = tx.QueryRowContext(ctx, `SELECT call_sha256, state, claim_until, outcome FROM craft_agent_requests
		WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=?`, b.WorkspaceID, b.Document.PageID, b.RunID, id).Scan(&prevHash, &state, &until, &outcome)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO craft_agent_requests(workspace_id,page_id,run_id,request_id,agent_id,tool,call_sha256,state,claim_until,created_at)
			VALUES(?,?,?,?,?,?,?,'pending',?,?)`, b.WorkspaceID, b.Document.PageID, b.RunID, id, b.AgentID, "pending", hash, now.Add(craftAgentClaimTTL).Unix(), now.Unix())
		if err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	case err != nil:
		return nil, err
	case prevHash != hash:
		return nil, craftagent.Refuse(craftagent.ReasonRequestReused, nil)
	case state == "done":
		var out craftagent.Outcome
		if !outcome.Valid || json.Unmarshal([]byte(outcome.String), &out) != nil {
			return nil, craftagent.Refuse(craftagent.ReasonUncertain, nil)
		}
		l.pictures.repeated(ctx, tx, &out)
		return &out, nil
	case until > now.Unix():
		return nil, craftagent.Refuse(craftagent.ReasonInFlight, nil)
	}
	// A pending claim past its deadline is taken over (see craftAgentClaimTTL).
	if _, err = tx.ExecContext(ctx, `UPDATE craft_agent_requests SET claim_until=? WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=? AND state='pending'`,
		now.Add(craftAgentClaimTTL).Unix(), b.WorkspaceID, b.Document.PageID, b.RunID, id); err != nil {
		return nil, err
	}
	return nil, tx.Commit()
}

// Finish stores the outcome a repeated request id replays. A save already
// finished its row in the saving transaction (savedTx); Finish then only
// completes the answer with what the save did not know (warnings, audit id).
func (l *craftAgentDBLedger) Finish(ctx context.Context, b craftagent.Binding, id string, out craftagent.Outcome) error {
	raw, err := craftAgentOutcomeJSON(out)
	if err != nil {
		return err
	}
	tx, err := l.m.writer(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version, base, undoOf any
	if out.Status == craftagent.StatusSaved {
		version, base = out.Version, out.BaseVersion
		if out.Undo != nil {
			undoOf = out.Undo.UndoesVersion
		}
	}
	// Only a pending request is finished; a done one is completed only with
	// its own saved answer (warnings, audit id). A late refusal of a call
	// whose claim was taken over never replaces a committed version's answer
	// (review M3).
	var savedVersion any
	if out.Status == craftagent.StatusSaved {
		savedVersion = out.Version
	}
	if _, err = tx.ExecContext(ctx, `UPDATE craft_agent_requests SET state='done', tool=?, outcome=?,
		version=COALESCE(version, ?), base_version=COALESCE(base_version, ?), undo_of=COALESCE(undo_of, ?)
		WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=?
		AND (state='pending' OR (version IS NOT NULL AND version=?))`,
		craftAgentToolName(out.Tool), raw, version, base, undoOf, b.WorkspaceID, b.Document.PageID, b.RunID, id, savedVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// Abandon gives back a pending claim that has no final answer.
func (l *craftAgentDBLedger) Abandon(ctx context.Context, b craftagent.Binding, id string) error {
	tx, err := l.m.writer(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM craft_agent_requests WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=? AND state='pending'`,
		b.WorkspaceID, b.Document.PageID, b.RunID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// AgentVersion answers undo: the base of a version this agent saved on this
// document through the tools (not an undo) in a run of this chat, within the
// retention (review M6).
func (l *craftAgentDBLedger) AgentVersion(ctx context.Context, b craftagent.Binding, v int64) (int64, bool, error) {
	var base int64
	err := l.m.human.pages.db.QueryRowContext(ctx, `SELECT q.base_version FROM craft_agent_requests q
		JOIN artifact_run_principals p ON p.run_id=q.run_id AND p.workspace_id=q.workspace_id AND p.agent_id=q.agent_id
		WHERE q.workspace_id=? AND q.page_id=? AND q.version=? AND q.state='done' AND q.undo_of IS NULL AND q.base_version IS NOT NULL
		AND q.agent_id=? AND p.chat_id=?
		ORDER BY q.created_at DESC LIMIT 1`, b.WorkspaceID, b.Document.PageID, v, b.AgentID, b.ChatID).Scan(&base)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return base, err == nil, err
}

// savedTx finishes the claimed row on the transaction that saves the agent's
// version: the ledger cannot say "pending" for a committed version, nor
// "saved" for a version that rolled back. A missing claim refuses the save.
func craftAgentLedgerSavedTx(ctx context.Context, tx *sql.Tx, rec craftagent.AuditRecord, out craftagent.Outcome) error {
	raw, err := craftAgentOutcomeJSON(out)
	if err != nil {
		return err
	}
	var undoOf any
	if rec.Undo != nil {
		undoOf = rec.Undo.UndoesVersion
	}
	b := rec.Binding
	res, err := tx.ExecContext(ctx, `UPDATE craft_agent_requests SET state='done', tool=?, version=?, base_version=?, undo_of=?, outcome=?
		WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=? AND state='pending'`,
		craftAgentToolName(rec.Tool), out.Version, rec.BaseVersion, undoOf, raw, b.WorkspaceID, b.Document.PageID, b.RunID, rec.RequestID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("craft agent request is not claimed")
	}
	return nil
}

// craftAgentLedgerCopiedTx finishes the claimed row on the transaction that
// stores the copy, as craftAgentLedgerSavedTx does for a version. The row has
// no version: the original keeps its own.
func craftAgentLedgerCopiedTx(ctx context.Context, tx *sql.Tx, b craftagent.Binding, out craftagent.Outcome) error {
	raw, err := craftAgentOutcomeJSON(out)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE craft_agent_requests SET state='done', tool=?, outcome=?
		WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=? AND state='pending'`,
		craftAgentToolName(out.Tool), raw, b.WorkspaceID, b.Document.PageID, b.RunID, out.RequestID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("craft agent request is not claimed")
	}
	return nil
}

func craftAgentToolName(tool string) string {
	if tool == "" || len(tool) > 64 {
		return "unknown"
	}
	return tool
}

// craftAgentOutcomeJSON is the stored answer: never document content. A
// read's result and replay commands are dropped; an outsized change list is
// cut so the row stays within craftAgentOutcomeMax.
func craftAgentOutcomeJSON(out craftagent.Outcome) (string, error) {
	out.Result, out.Replayed = nil, false
	if out.Editor != nil {
		ev := *out.Editor
		ev.Commands = nil
		out.Editor = &ev
	}
	for {
		raw, err := json.Marshal(out)
		if err != nil {
			return "", err
		}
		if len(raw) <= craftAgentOutcomeMax {
			return string(raw), nil
		}
		switch {
		case len(out.Warnings) > 0:
			out.Warnings = nil
		case len(out.Changes) > 1:
			out.Changes = out.Changes[:len(out.Changes)/2]
			if out.Editor != nil {
				ev := *out.Editor
				ev.Changes = out.Changes
				out.Editor = &ev
			}
		case out.Stored != nil:
			out.Stored = nil
		default:
			out.Changes, out.Editor = nil, nil
		}
	}
}
