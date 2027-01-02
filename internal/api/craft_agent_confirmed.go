package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// craftConfirmedRunKey carries the run whose one confirmed call the server is
// making. That run may have ended; nothing else about it is checked less.
type craftConfirmedRunKey struct{}

func craftRunConfirmed(ctx context.Context, run string) bool {
	confirmed, _ := ctx.Value(craftConfirmedRunKey{}).(string)
	return confirmed != "" && confirmed == run
}

// resolveCraftRun is the authority of a chat run that uses Craft tools.
func resolveCraftRun(ctx context.Context, q runauthority.Queryer, run, agent, workspace string) (runauthority.Authority, error) {
	if craftRunConfirmed(ctx, run) {
		return runauthority.ResolveEnded(ctx, q, run, agent, workspace)
	}
	return runauthority.Resolve(ctx, q, run, agent, workspace)
}

// craftConfirmationRow is one question with what became of it.
type craftConfirmationRow struct {
	view    craftAgentConfirmationView
	stored  string // the state in the database
	expires int64
	// finished: the change was made or refused for good.
	finished bool
	// call is the exact call the person was asked about. Its Params are empty
	// once it is over, and for a question from before they were kept.
	call                              craftagent.Call
	workspace, chat, agent, user, run string
}

const craftConfirmationColumns = `SELECT id,page_id,app,tool,base_version,summary,state,expires_at,run_id,COALESCE(request_id,''),COALESCE(params,'')
 FROM craft_agent_confirmations WHERE workspace_id=? AND chat_id=? AND agent_id=? AND user_id=?`

func (m *craftNativeAgentManager) craftConfirmation(ctx context.Context, workspace, chat, agent, user, id string, now time.Time) (craftConfirmationRow, error) {
	rows, err := m.craftConfirmations(ctx, now, craftConfirmationColumns+` AND id=?`, workspace, chat, agent, user, id)
	if err != nil {
		return craftConfirmationRow{}, err
	}
	if len(rows) == 0 {
		return craftConfirmationRow{}, sql.ErrNoRows
	}
	return rows[0], nil
}

// craftAgentAnswers tells the agent what became of its questions in this chat:
// the run that asked does not learn it, and a later one must not guess.
func (m *craftNativeAgentManager) craftAgentAnswers(ctx context.Context, a *artifactRunAuthority) ([]craftAgentConfirmationView, error) {
	rows, err := m.craftConfirmations(ctx, time.Now(), craftConfirmationColumns+` ORDER BY created_at DESC,rowid DESC LIMIT 10`, a.WorkspaceID, a.ChatID, a.AgentID, a.HumanUserID)
	if err != nil {
		return nil, err
	}
	var out []craftAgentConfirmationView
	for _, q := range rows {
		out = append(out, q.view)
	}
	return out, nil
}

// craftConfirmations reads questions and their results in one snapshot. args
// start with the workspace, chat, agent and person.
func (m *craftNativeAgentManager) craftConfirmations(ctx context.Context, now time.Time, query string, args ...any) ([]craftConfirmationRow, error) {
	// ReadOnly: a waiting card asks every few seconds, and a default
	// transaction would take the write lock each time (_txlock=immediate).
	tx, err := m.human.pages.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []craftConfirmationRow
	for rows.Next() {
		q := craftConfirmationRow{workspace: args[0].(string), chat: args[1].(string), agent: args[2].(string), user: args[3].(string)}
		v := &q.view
		var params string
		if err := rows.Scan(&v.ID, &v.PageID, &v.App, &v.Tool, &v.BaseVersion, &v.Summary, &q.stored, &q.expires, &q.run, &q.call.RequestID, &params); err != nil {
			return nil, err
		}
		v.State, v.ExpiresAt = q.stored, time.Unix(q.expires, 0).UTC().Format(time.RFC3339)
		q.call.Tool, q.call.BaseVersion, q.call.ConfirmationID = v.Tool, v.BaseVersion, v.ID
		if err := restoreCraftConfirmationCall(&q.call, params); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for i := range out {
		if err := out[i].result(ctx, tx, now); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// result reads what became of a confirmed change. The ledger row is written in
// the transaction that saves the version, so without one nothing was changed.
func (q *craftConfirmationRow) result(ctx context.Context, tx *sql.Tx, now time.Time) error {
	v := &q.view
	expired := now.Unix() >= q.expires
	switch q.stored {
	case "confirmed", "used":
	case "pending":
		if expired {
			v.State = "expired"
		}
		return nil
	default:
		return nil
	}
	var raw sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT outcome FROM craft_agent_requests WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=? AND state='done'`,
		q.workspace, v.PageID, q.run, q.call.RequestID).Scan(&raw)
	if err == nil {
		var out craftagent.Outcome
		if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
			return err
		}
		v.State, v.Version, q.finished = "used", out.Version, true
		if out.Refusal != nil {
			v.Version, v.Reason, v.Message = 0, out.Refusal.Reason, craftConfirmedMessage(out.Refusal.Reason)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// While an attempt runs its result is open, also past the question's
	// expiry: the engine may take longer than what was left of it.
	var running bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_requests WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=? AND state='pending' AND claim_until>?)`,
		q.workspace, v.PageID, q.run, q.call.RequestID, now.Unix()).Scan(&running); err != nil {
		return err
	}
	if running {
		v.State = "confirmed"
		return nil
	}
	var head int64
	if err := tx.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, q.workspace, v.PageID).Scan(&head); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	switch {
	case head != v.BaseVersion:
		v.State, v.Reason, v.Message, q.finished = "used", craftagent.ReasonVersionMoved, craftConfirmedMessage(craftagent.ReasonVersionMoved), true
	case expired:
		v.State = "expired"
	default:
		v.State = "confirmed"
	}
	return nil
}

// decideCraftConfirmation records the person's answer to a pending question
// and returns the state that holds, theirs or an earlier one.
func (m *craftNativeAgentManager) decideCraftConfirmation(ctx context.Context, id, decision string, now time.Time) (string, error) {
	tx, err := m.writer(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	state := "confirmed"
	if decision == "cancel" {
		state = "declined"
	}
	if _, err = tx.ExecContext(ctx, `UPDATE craft_agent_confirmations SET state=?,decided_at=?,params=CASE WHEN ?='declined' THEN NULL ELSE params END WHERE id=? AND state='pending'`, state, now.Unix(), state, id); err != nil {
		return "", err
	}
	if err = tx.QueryRowContext(ctx, `SELECT state FROM craft_agent_confirmations WHERE id=?`, id).Scan(&state); err != nil {
		return "", err
	}
	return state, tx.Commit()
}

// makeConfirmedChange makes the call the person confirmed, as the agent would:
// the same binding, grant, consent, lease, base version and ledger, under the
// authority of the run that asked. A repeat never applies twice. It returns why
// nothing was changed, or nil.
func (m *craftNativeAgentManager) makeConfirmedChange(ctx context.Context, q craftConfirmationRow) *craftagent.Refusal {
	pages := m.human.pages
	a := &artifactRunAuthority{WorkspaceID: q.workspace, AgentID: q.agent, RunID: q.run, HumanUserID: q.user, ChatID: q.chat}
	var role string
	err := pages.db.QueryRowContext(ctx, `SELECT p.crew_id,p.message_id,m.role FROM artifact_run_principals p JOIN workspace_members m ON m.workspace_id=p.workspace_id AND m.user_id=p.human_user_id
 WHERE p.run_id=? AND p.workspace_id=? AND p.agent_id=? AND p.human_user_id=? AND p.chat_id=?`, a.RunID, a.WorkspaceID, a.AgentID, a.HumanUserID, a.ChatID).Scan(&a.CrewID, &a.MessageID, &role)
	if err != nil || pages.artifactMasterToken == "" {
		return craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	// The change is finished even when the person closes the chat. The context
	// is an agent call's, not the person's session.
	run, cancel := context.WithTimeout(context.Background(), craftNativeChatRunEngineWindow)
	defer cancel()
	run = context.WithValue(run, craftConfirmedRunKey{}, a.RunID)
	run = withArtifactRunSignIn(context.WithValue(run, artifactRunKey{}, a), a)
	run = context.WithValue(run, ctxUser, &AuthUser{ID: a.HumanUserID})
	run = context.WithValue(run, ctxWorkspaceID, a.WorkspaceID)
	run = context.WithValue(run, ctxRole, role)
	req, err := http.NewRequestWithContext(run, http.MethodPost, "/", nil)
	if err != nil {
		return craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	// The run's own capability: its binding may still be in memory.
	req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(pages.artifactMasterToken, a.WorkspaceID, a.CrewID), a.WorkspaceID, a.AgentID, a.RunID))
	svc, bound, adapter, bctx, refusal := m.bindCraftAgent(req, a, q.view.PageID)
	if refusal != nil {
		return refusal
	}
	if bound.Document.App != q.view.App {
		return craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	out := svc.Call(bctx, adapter, bound, q.call)
	if svc.Auditor == nil {
		m.auditCraftAgentOutcome(bctx, bound, q.call, out)
	}
	if out.Refusal == nil || out.Refusal.Retry != craftagent.RetrySameRequest {
		// Over: the parameters are not needed again.
		if tx, err := m.writer(run); err == nil {
			_, err = tx.ExecContext(run, `UPDATE craft_agent_confirmations SET params=NULL WHERE id=?`, q.view.ID)
			if err = errors.Join(err, tx.Commit()); err != nil {
				slog.Warn("craft confirmation parameters not cleared", "confirmation_id", q.view.ID, "error", err)
			}
		}
	}
	return out.Refusal
}

// craftConfirmationSweep is how often parameters of expired questions are cleared.
const craftConfirmationSweep = time.Minute

// startConfirmationSweep clears the parameters of expired questions until the
// manager closes.
func (m *craftNativeAgentManager) startConfirmationSweep(interval time.Duration) {
	if m == nil || !m.enabled {
		return
	}
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			if err := m.clearExpiredConfirmations(m.ctx, time.Now()); err != nil && m.ctx.Err() == nil {
				slog.Warn("expired craft confirmations not cleared", "error", err)
			}
			select {
			case <-m.ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (m *craftNativeAgentManager) clearExpiredConfirmations(ctx context.Context, now time.Time) error {
	// Read first: the writer is shared and there is usually nothing to clear.
	var any bool
	if err := m.human.pages.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_confirmations WHERE expires_at<=? AND params IS NOT NULL)`, now.Unix()).Scan(&any); err != nil || !any {
		return err
	}
	tx, err := m.writer(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE craft_agent_confirmations SET params=NULL WHERE expires_at<=? AND params IS NOT NULL`, now.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// craftConfirmedMessage tells the person why the change they confirmed was not
// made. The refusal's own texts speak to the agent.
func craftConfirmedMessage(reason string) string {
	switch reason {
	case craftagent.ReasonVersionMoved, craftagent.ReasonConsentStale, craftagent.ReasonLeaseLost:
		return "Nothing was changed: the document has a newer version than the one the agent read. Ask the agent to try again."
	case craftagent.ReasonHolderHuman:
		return "Nothing was changed: the document is being edited. Save your work, then ask the agent to try again."
	case craftagent.ReasonConsent, craftagent.ReasonProposal, craftagent.ReasonAgentPolicy, craftagent.ReasonFeatureOff:
		return "Nothing was changed: the agent is not allowed to edit this document."
	case craftagent.ReasonNotBound:
		return "Nothing was changed: the agent no longer has access to this document. Send it a new message to try again."
	case craftagent.ReasonSource:
		return "Nothing was changed: a file can no longer be used, or more people can open the document now. Ask the agent to try again."
	case craftagent.ReasonLostFidelity, craftagent.ReasonNotSavable:
		return "Nothing was changed: saving would have lost part of the document."
	case craftagent.ReasonBusy, craftagent.ReasonInFlight, craftagent.ReasonUncertain, craftagent.ReasonCalculating:
		return "The change is not finished yet. Try again in a moment."
	}
	return "Nothing was changed: the change could not be made."
}
