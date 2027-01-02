package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/paymaster"
)

// chatStartVisibleSQL hides a chat the first-send endpoint created whose
// first message has not arrived (chat v5, N5). The endpoint creates the chat
// before the files and the workbook import of the same Send; when one of
// those fails the chat exists but the person was told nothing was sent, so no
// list may show it. A retry with the same key resumes it, and
// expireChatStartRequests removes it once the key is abandoned.
//
// Keyed on the absence of any conversation message rather than on the
// recorded message id: a send whose answer was lost has a saved message but
// no id yet, and is a real chat. So is one whose first message was queued
// (queued_item_id): the person was told it waits in that chat.
const chatStartVisibleSQL = `NOT EXISTS (SELECT 1 FROM chat_start_requests csr
	WHERE csr.chat_id = c.id AND csr.message_id IS NULL AND csr.queued_item_id IS NULL
	  AND NOT EXISTS (SELECT 1 FROM conversation_messages csm WHERE csm.session_id = c.id))`

// chatLiveState is what the chat list says about a session beyond its row
// (chat v5, L3): the four states the v5 list subtitles from.
type chatLiveState struct {
	PendingAsk      bool
	PendingApproval bool
	Running         bool
	InterruptedAt   string
	// Held says why a session's run cannot go on (chatRunHeld*): its run
	// started but the agent cannot run, or its message waits for a model
	// credential. A held session is not running.
	Held string
}

// Why a session's run is held. The same two causes the run preflight reports
// as blocking (payer missing, hard budget exceeded).
const (
	chatRunHeldMissingCredential = "missing_credential"
	chatRunHeldBudgetReached     = "budget_reached"
)

// agentRunBlock says whether the agent cannot run at all right now: no model
// credential it can use, or a hard budget over its scope exceeded. "" when it
// can run or the answer is unknown.
func agentRunBlock(r *http.Request, db *sql.DB, workspaceID, agentID string) (string, error) {
	ready, err := resolveAgentCredentialReadiness(r, db, workspaceID, agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if ready != nil && ready.ModelCredential.State == "missing" {
		return chatRunHeldMissingCredential, nil
	}
	var crew string
	err = db.QueryRowContext(r.Context(), `SELECT COALESCE(crew_id,'') FROM agents WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, agentID, workspaceID).Scan(&crew)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// ReadOnly matters: the database runs with _txlock=immediate, so a
	// default BeginTx takes the database-wide write lock. The chat list asks
	// this once per agent with a running chat, and the page asks for every
	// agent at once: with the write lock those reads queued behind each other
	// and behind any writer (busy-wait included).
	tx, err := db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	statuses, err := paymaster.CheckTx(r.Context(), tx, paymaster.Scope{WorkspaceID: workspaceID, CrewID: crew, AgentID: agentID})
	if err != nil {
		return "", err
	}
	for _, s := range statuses {
		if s.Budget.Mode == paymaster.ModeHard && s.State == paymaster.StateExceeded {
			return chatRunHeldBudgetReached, nil
		}
	}
	return "", nil
}

// holdChatStates marks the sessions whose run cannot go on: a session the
// list would call running while the agent cannot run, and a session whose
// message waits for a model credential (B9). Neither is running.
//
// The agent's run block only changes a running session, so it is read only
// when the page has one: it resolves the credentials and the budgets, and the
// chat page reloads the list of every agent several times per chat turn.
func (h *AgentHandler) holdChatStates(r *http.Request, workspaceID, agentID string, chatIDs []string, states map[string]*chatLiveState) error {
	anyRunning := false
	for _, id := range chatIDs {
		if s := states[id]; s != nil && s.Running {
			anyRunning = true
			break
		}
	}
	block := ""
	if anyRunning {
		var err error
		block, err = agentRunBlock(r, h.db, workspaceID, agentID)
		if err != nil {
			// Advisory: the list still answers, with the run states as read.
			h.logger.Warn("chat list: cannot tell whether the agent can run", "agent_id", agentID, "error", err)
			block = ""
		}
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(chatIDs)), ",")
	args := make([]any, 0, len(chatIDs))
	for _, id := range chatIDs {
		args = append(args, id)
	}
	rows, err := h.db.QueryContext(r.Context(), `SELECT DISTINCT chat_id FROM chat_credential_waits WHERE reason = '' AND chat_id IN (`+in+`)`, args...)
	if err != nil {
		return err
	}
	waiting := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		waiting[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range chatIDs {
		s := states[id]
		switch {
		case s != nil && s.Running && block != "":
			s.Running, s.Held = false, block
		case waiting[id]:
			if s == nil {
				s = &chatLiveState{}
				states[id] = s
			}
			s.Running, s.Held = false, chatRunHeldMissingCredential
		}
	}
	return nil
}

// Stop origins of a run that ended because the host lost it, not because
// anybody asked it to stop (internal/server/recovered_stop_history.go).
var interruptedStopOrigins = map[string]bool{
	"recovered_absence":       true,
	"detached_confirmed_gone": true,
}

// chatLiveStates reads the live state of every chat on one page in ONE
// statement, keyed by chat id (missing key == nothing to say).
//
// Only authorised data feeds it:
//
//   - the chats are the page the caller may already read;
//   - an ask or an approval counts only when its inbox item is open AND
//     visible to this caller under the inbox's own audience rule
//     (inboxVisibilityClause) — the item is how a decision waits for a
//     person, so "waiting for the viewer" is exactly that predicate. A TEXT
//     escalation is the agent asking a question; CREDENTIAL and LINK are the
//     agent waiting for an approval;
//   - running and interrupted come from the latest run of the chat:
//     chat_run_audits names the chat's runs (the bridge records one before
//     every chat run) and the journal holds that run's start and end. The
//     latest run is the highest rowid, which is insertion order. A run that
//     started and has no end is running; one whose end is a recovered stop
//     (or a cancel/fail with a recovery stop origin) was interrupted by a
//     restart or host recovery. A person's Stop is `agent_stop` and is not
//     an interruption.
func (h *AgentHandler) chatLiveStates(ctx context.Context, workspaceID, userID, role string, chatIDs []string) (map[string]*chatLiveState, error) {
	out := make(map[string]*chatLiveState, len(chatIDs))
	if len(chatIDs) == 0 {
		return out, nil
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(chatIDs)), ",")
	vis, visArgs := inboxVisibilityClause(userID, role)

	args := make([]any, 0, 2*len(chatIDs)+len(visArgs)+2)
	args = append(args, workspaceID)
	for _, id := range chatIDs {
		args = append(args, id)
	}
	args = append(args, workspaceID)
	for _, id := range chatIDs {
		args = append(args, id)
	}
	args = append(args, visArgs...)

	rows, err := h.db.QueryContext(ctx, `
		SELECT a.chat_id, 'run', j.entry_type, j.ts,
		       COALESCE(CASE WHEN json_valid(j.payload) THEN json_extract(j.payload, '$.metadata.stop_origin') END, '')
		FROM chat_run_audits a
		JOIN journal_entries j ON j.trace_id = a.run_id AND j.workspace_id = ?
		 AND j.entry_type IN ('run.started','run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')
		WHERE a.chat_id IN (`+in+`)
		  AND a.rowid = (SELECT MAX(b.rowid) FROM chat_run_audits b WHERE b.chat_id = a.chat_id)
		UNION ALL
		SELECT esc.chat_id, 'esc', esc.type, esc.created_at, ''
		FROM escalations esc
		WHERE esc.workspace_id = ? AND esc.chat_id IN (`+in+`)
		  AND esc.status = 'PENDING' AND esc.deleted_at IS NULL
		  AND EXISTS (SELECT 1 FROM inbox_items
		      WHERE inbox_items.workspace_id = esc.workspace_id AND inbox_items.kind = 'escalation'
		        AND inbox_items.source_id = esc.id AND inbox_items.state <> 'resolved'`+vis+`)
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type runEnd struct {
		started bool
		endType string
		endAt   string
		endStop string
		hasEnd  bool
	}
	runs := map[string]*runEnd{}
	get := func(id string) *chatLiveState {
		s := out[id]
		if s == nil {
			s = &chatLiveState{}
			out[id] = s
		}
		return s
	}
	for rows.Next() {
		var chatID, source, kind, at, stop string
		if err := rows.Scan(&chatID, &source, &kind, &at, &stop); err != nil {
			return nil, err
		}
		if source == "esc" {
			if strings.EqualFold(kind, "TEXT") {
				get(chatID).PendingAsk = true
			} else {
				get(chatID).PendingApproval = true
			}
			continue
		}
		r := runs[chatID]
		if r == nil {
			r = &runEnd{}
			runs[chatID] = r
		}
		if kind == "run.started" {
			r.started = true
			continue
		}
		// Two ends for one run (a cancel the run wrote and a recovered stop) —
		// the later one is the last word.
		if !r.hasEnd || at > r.endAt {
			r.hasEnd, r.endType, r.endAt, r.endStop = true, kind, at, stop
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for chatID, r := range runs {
		switch {
		case !r.hasEnd && r.started:
			get(chatID).Running = true
		case r.hasEnd && (r.endType == "run.recovered_stop" || ((r.endType == "run.cancelled" || r.endType == "run.failed") && interruptedStopOrigins[r.endStop])):
			get(chatID).InterruptedAt = r.endAt
		}
	}
	return out, nil
}
