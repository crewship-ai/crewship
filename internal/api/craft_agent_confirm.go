package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The confirmation flow of agent writes that change original content
// (KONTRAKT 7b): craft_call answers needs_confirmation with a question the
// chat shows to the person with Confirm / Cancel; the person answers through
// POST /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{id}. On
// Confirm the server makes that exact call itself, once (craft_agent_confirmed.go):
// the run that asked has usually ended by then. An agent still running may
// repeat the call with confirmation_id and gets the same answer.
const (
	craftAgentConfirmTTL       = 10 * time.Minute
	craftAgentConfirmRetention = 24 * time.Hour
)

type craftAgentConfirmations struct {
	m   *craftNativeAgentManager
	now func() time.Time
}

func (c *craftAgentConfirmations) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *craftAgentConfirmations) Ask(ctx context.Context, b craftagent.Binding, t craftagent.Tool, call craftagent.Call, sha, summary string) (craftagent.Confirmation, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return craftagent.Confirmation{}, err
	}
	id := "cfm_" + hex.EncodeToString(raw[:])
	now := c.clock()
	expires := now.Add(craftAgentConfirmTTL)
	tx, err := c.m.writer(ctx)
	if err != nil {
		return craftagent.Confirmation{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM craft_agent_confirmations WHERE rowid IN (
		SELECT rowid FROM craft_agent_confirmations WHERE expires_at < ? LIMIT ?)`, now.Add(-craftAgentConfirmRetention).Unix(), craftAgentPruneBatch); err != nil {
		return craftagent.Confirmation{}, err
	}
	// The writer fence serializes lookup and insert. A lost response must
	// not create a second decision or extend the original deadline.
	var prior craftagent.Confirmation
	var deadline int64
	err = tx.QueryRowContext(ctx, `SELECT id,summary,tool,page_id,base_version,expires_at
		FROM craft_agent_confirmations
		WHERE workspace_id=? AND chat_id=? AND page_id=? AND run_id=? AND user_id=? AND agent_id=?
		  AND app=? AND tool=? AND request_id=? AND call_sha256=? AND base_version=? AND expires_at>?
		ORDER BY created_at, rowid LIMIT 1`,
		b.WorkspaceID, b.ChatID, b.Document.PageID, b.RunID, b.UserID, b.AgentID, b.Document.App, t.Name, call.RequestID, sha, call.BaseVersion, now.Unix()).
		Scan(&prior.ID, &prior.Summary, &prior.Tool, &prior.PageID, &prior.BaseVersion, &deadline)
	if err == nil {
		prior.ExpiresAt = time.Unix(deadline, 0).UTC().Format(time.RFC3339)
		return prior, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return craftagent.Confirmation{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO craft_agent_confirmations(id,workspace_id,page_id,chat_id,run_id,user_id,agent_id,app,tool,call_sha256,base_version,summary,expires_at,created_at,request_id,params)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, b.WorkspaceID, b.Document.PageID, b.ChatID, b.RunID, b.UserID, b.AgentID, b.Document.App, t.Name, sha, call.BaseVersion, summary, expires.Unix(), now.Unix(), call.RequestID, craftConfirmationCall(call)); err != nil {
		return craftagent.Confirmation{}, err
	}
	if err = tx.Commit(); err != nil {
		return craftagent.Confirmation{}, err
	}
	return craftagent.Confirmation{ID: id, Summary: summary, Tool: t.Name, PageID: b.Document.PageID, BaseVersion: call.BaseVersion, ExpiresAt: expires.UTC().Format(time.RFC3339)}, nil
}

// craftConfirmationCall is what a question keeps of its call: the parameters,
// or for a copy [parameters, copy_as].
func craftConfirmationCall(call craftagent.Call) sql.NullString {
	kept := string(call.Params)
	if call.CopyAs != "" && kept != "" {
		name, _ := json.Marshal(call.CopyAs)
		kept = "[" + kept + "," + string(name) + "]"
	}
	return sql.NullString{String: kept, Valid: kept != ""}
}

// restoreCraftConfirmationCall is craftConfirmationCall read back.
func restoreCraftConfirmationCall(call *craftagent.Call, kept string) error {
	if !strings.HasPrefix(kept, "[") {
		call.Params = json.RawMessage(kept)
		return nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal([]byte(kept), &parts); err != nil || len(parts) != 2 {
		return errors.New("craft confirmation: unreadable call")
	}
	call.Params = parts[0]
	return json.Unmarshal(parts[1], &call.CopyAs)
}

// OwnDocument: this agent created the document empty for this person in this
// chat, its edits are not off, and no version up to version is anybody else's.
// A document made from a file is not its own: the file may be the person's.
func (c *craftAgentConfirmations) OwnDocument(ctx context.Context, b craftagent.Binding, version int64) (bool, error) {
	var name, params, first string
	err := c.m.human.pages.db.QueryRowContext(ctx, `SELECT p.name,c.params_sha256,COALESCE((SELECT json_extract(f.value,'$.hash') FROM artifact_versions v, json_each(v.manifest_json,'$.files') f
  WHERE v.workspace_id=c.workspace_id AND v.page_id=c.page_id AND v.version=1 AND f.key=json_extract(v.manifest_json,'$.entry_point')),'')
 FROM craft_agent_created_documents c
 JOIN artifact_project_origins o ON o.page_id=c.page_id AND o.workspace_id=c.workspace_id
 JOIN pages p ON p.id=c.page_id AND p.workspace_id=c.workspace_id AND p.owner_user_id=o.human_user_id AND p.owner_crew_id IS NULL
 WHERE c.page_id=? AND c.workspace_id=? AND c.application=? AND c.state='ready' AND c.edits_off_at IS NULL
  AND o.chat_id=? AND o.human_user_id=? AND o.agent_id=?
  AND NOT EXISTS(SELECT 1 FROM artifact_versions v WHERE v.workspace_id=c.workspace_id AND v.page_id=c.page_id AND v.version<=? AND v.actor<>?)`,
		b.Document.PageID, b.WorkspaceID, b.Document.App, b.ChatID, b.UserID, b.AgentID, version, "agent:"+b.AgentID).Scan(&name, &params, &first)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if params == craftCreateParams(b.Document.App, name, "") {
		return true, nil
	}
	// Renamed since, or made from a file: then its first version tells.
	_, blank, ok := craftapps.Blank(b.Document.App)
	digest := sha256.Sum256(blank)
	return ok && first == hex.EncodeToString(digest[:]), nil
}

func (c *craftAgentConfirmations) Consume(ctx context.Context, b craftagent.Binding, t craftagent.Tool, call craftagent.Call, sha string) error {
	tx, err := c.m.writer(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var (
		page, run, user, tool, rowSHA, state string
		base, expires                        int64
	)
	err = tx.QueryRowContext(ctx, `SELECT page_id, run_id, user_id, tool, call_sha256, base_version, state, expires_at FROM craft_agent_confirmations WHERE id=? AND workspace_id=? AND request_id=? AND agent_id=? AND chat_id=? AND app=?`,
		call.ConfirmationID, b.WorkspaceID, call.RequestID, b.AgentID, b.ChatID, b.Document.App).Scan(&page, &run, &user, &tool, &rowSHA, &base, &state, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return craftagent.Refuse(craftagent.ReasonConfirmInvalid, nil)
	}
	if err != nil {
		return err
	}
	switch {
	case page != b.Document.PageID || run != b.RunID || user != b.UserID || tool != t.Name || rowSHA != sha || base != call.BaseVersion:
		return craftagent.Refuse(craftagent.ReasonConfirmInvalid, nil)
	case c.clock().Unix() >= expires:
		return craftagent.Refuse(craftagent.ReasonConfirmInvalid, map[string]string{"expired": "true"})
	case state == "used":
		// Only a retry that reclaimed this exact write can resume. A terminal
		// result is replayed by the ledger before reaching this point.
		var claimed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_requests
            WHERE workspace_id=? AND page_id=? AND run_id=? AND request_id=? AND agent_id=?
              AND call_sha256=? AND state='pending' AND claim_until>?)`,
			b.WorkspaceID, page, run, call.RequestID, b.AgentID, sha, c.clock().Unix()).Scan(&claimed); err != nil {
			return err
		}
		if !claimed {
			return craftagent.Refuse(craftagent.ReasonConfirmInvalid, nil)
		}
		return nil
	case state == "pending":
		return craftagent.Refuse(craftagent.ReasonConfirmPending, nil)
	case state == "declined":
		return craftagent.Refuse(craftagent.ReasonConfirmDeclined, nil)
	}
	res, err := tx.ExecContext(ctx, `UPDATE craft_agent_confirmations SET state='used' WHERE id=? AND state='confirmed'`, call.ConfirmationID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return craftagent.Refuse(craftagent.ReasonConfirmInvalid, nil)
	}
	return tx.Commit()
}

// craftAgentConfirmationView is what the chat card and the CLI read.
type craftAgentConfirmationView struct {
	ID          string `json:"id"`
	PageID      string `json:"page_id"`
	App         string `json:"app"`
	Tool        string `json:"tool"`
	BaseVersion int64  `json:"base_version"`
	Summary     string `json:"summary"`
	// State is pending, confirmed, declined, used or expired.
	State     string `json:"state"`
	ExpiresAt string `json:"expires_at"`
	// Version is the version the change saved. Reason and Message say why it
	// was not made: for good when State is used, not yet when it is confirmed.
	Version int64  `json:"version,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// craftAgentConfirmationAnswer is the person's answer.
type craftAgentConfirmationAnswer struct {
	// Decision is "confirm" or "cancel".
	Decision string `json:"decision"`
}

// confirmation answers GET and POST .../chats/{chatId}/craft-confirmations/{confirmationId}.
// Only the person whose message started the run sees or answers it; anyone
// else gets 404, as for a question that does not exist.
func (m *craftNativeAgentManager) confirmation(w http.ResponseWriter, r *http.Request) {
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	ws := WorkspaceIDFromContext(r.Context())
	id, chat, agent := r.PathValue("confirmationId"), r.PathValue("chatId"), r.PathValue("agentId")
	// The chat's current audience, as for the chat's files.
	if m.documents != nil && m.documents.sharedFiles != nil {
		if _, ok := m.documents.sharedFiles.resolveChatScope(w, r, agent, chat, ws); !ok {
			return
		}
	}
	decision := ""
	if r.Method == http.MethodPost {
		var body craftAgentConfirmationAnswer
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil || (body.Decision != "confirm" && body.Decision != "cancel") {
			replyError(w, http.StatusBadRequest, `decision must be "confirm" or "cancel"`)
			return
		}
		decision = body.Decision
	}
	now := time.Now()
	q, err := m.craftConfirmation(r.Context(), ws, chat, agent, source.UserID, id, now)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "confirmation not found")
		return
	}
	if err != nil {
		replyError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	switch {
	case decision == "":
		writeJSON(w, http.StatusOK, q.view)
		return
	case q.stored == "pending" && now.Unix() >= q.expires:
		replyCode(w, http.StatusConflict, "confirmation_expired", "This question expired. Nothing was changed.")
		return
	case q.stored == "pending":
		if q.stored, err = m.decideCraftConfirmation(r.Context(), id, decision, now); err != nil {
			replyError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
	}
	// Whoever answered first decided; the same answer again is no conflict.
	if (q.stored == "declined") != (decision == "cancel") {
		replyCode(w, http.StatusConflict, "confirmation_answered", "This question was already answered.")
		return
	}
	var refusal *craftagent.Refusal
	if decision == "confirm" && !q.finished && now.Unix() < q.expires && len(q.call.Params) > 0 {
		_ = http.NewResponseController(w).SetWriteDeadline(now.Add(craftNativeChatRunWriteWindow))
		refusal = m.makeConfirmedChange(r.Context(), q)
	}
	if q, err = m.craftConfirmation(r.Context(), ws, chat, agent, source.UserID, id, time.Now()); err != nil {
		replyError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if refusal != nil && q.view.State == "confirmed" {
		q.view.Reason, q.view.Message = refusal.Reason, craftConfirmedMessage(refusal.Reason)
	}
	writeJSON(w, http.StatusOK, q.view)
}
