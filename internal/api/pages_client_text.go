package api

import (
	"context"
	"database/sql"
	"net/http"
	"slices"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * What a client wrote can hold an instruction, or something about another
 * client. An agent that has read it writes into an App that clients open only
 * with the consent of the owner, who selects Show. So does one that has read a
 * row which waits for that: another chat may have put the text there. The chat
 * remembers it, not the run: the next run goes on with the same conversation.
 * Work handed on to another agent and routines have no way to write rows of an
 * App, and what they return comes back to this chat. While anyone with the
 * link can open the App, every row of an agent waits. What an agent that has
 * read clients writes waits in every App, also one without clients of its own:
 * it may get them later, and its team is not who the client wrote to.
 */

// noteClientTextRead remembers in the transaction of a read that the chat of
// this run holds text of clients. A person who reads changes nothing.
func (h *PageHandler) noteClientTextRead(ctx context.Context, tx *sql.Tx) error {
	run, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority)
	if run == nil {
		return nil
	}
	// The read fails when there is no such chat to remember it.
	return execOneRow(ctx, tx, `UPDATE chats SET client_text_read_at=COALESCE(client_text_read_at,?) WHERE id=? AND workspace_id=?`, tsformat.Format(h.clock.Now()), run.ChatID, run.WorkspaceID)
}

// noteWaitingRead is noteClientTextRead for rows that wait for the owner, which
// may hold what an agent took over from clients in another chat. writers wrote
// them last. What this chat wrote itself brings nothing new into it.
func (h *PageHandler) noteWaitingRead(ctx context.Context, tx *sql.Tx, writers []string) error {
	run, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority)
	if run == nil {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT 'agent:'||agent_id||':'||run_id FROM artifact_run_principals WHERE workspace_id=? AND chat_id=?`, run.WorkspaceID, run.ChatID)
	if err != nil {
		return err
	}
	defer rows.Close()
	own := map[string]bool{}
	for rows.Next() {
		var by string
		if err := rows.Scan(&by); err != nil {
			return err
		}
		own[by] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !slices.ContainsFunc(writers, func(by string) bool { return !own[by] }) {
		return nil
	}
	return h.noteClientTextRead(ctx, tx)
}

// noteWaitingEntry is noteWaitingRead in a transaction of its own.
func (h *PageHandler) noteWaitingEntry(ctx context.Context, writer string) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := h.noteWaitingRead(ctx, tx, []string{writer}); err != nil {
		return err
	}
	return tx.Commit()
}

// agentRowsWait decides whether rows that the run of r writes into k wait for
// the owner. It is nil for a person.
func (h *PageHandler) agentRowsWait(r *http.Request, k artifacts.VersionKey) func(context.Context, *sql.Tx) (bool, error) {
	run, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
	if run == nil {
		return nil
	}
	return func(ctx context.Context, tx *sql.Tx) (waits bool, err error) {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_client_releases WHERE page_id=? AND workspace_id=? AND public_id IS NOT NULL)
			OR NOT EXISTS(SELECT 1 FROM chats WHERE id=? AND workspace_id=? AND client_text_read_at IS NULL)`, k.PageID, k.WorkspaceID, run.ChatID, run.WorkspaceID).Scan(&waits)
		return waits, err
	}
}
