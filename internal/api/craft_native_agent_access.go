package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// What an agent's Sheet refusal means for the person who would attach the
// Sheet. The reason is the one the agent itself would be told; the detail is
// finer and only for the caller, who may read the Sheet.
const (
	craftSheetDetailWorkspaceFlag = "workspace_flag_off"
	craftSheetDetailChat          = "chat_not_private"
	craftSheetDetailNotSheet      = "not_a_sheet"
	craftSheetDetailNotOwner      = "not_owner"
	craftSheetDetailShared        = "not_in_personal_space"
	craftSheetDetailShareEdit     = "needs_edit_in_share"
	craftSheetDetailAgent         = "agent_unavailable"
	craftSheetDetailNoWrite       = "no_write_access"
	craftSheetDetailAgentsClosed  = "agents_" // + the administrator's mode reason
)

type craftNativeAgentAccessHolder struct {
	Kind string `json:"kind"`
	Mine bool   `json:"mine"`
}

// craftNativeAgentAccessResponse answers one question: if the caller attaches
// this Sheet to the next message in this chat, may the agent change it?
type craftNativeAgentAccessResponse struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// Holder is who edits the Sheet now, when anyone does. An agent's hold is
	// short and never a refusal here.
	Holder *craftNativeAgentAccessHolder `json:"holder,omitempty"`
	// MaxSheets is how many Sheets one message may attach for the agent to
	// change; with more, the agent may change none.
	MaxSheets int `json:"max_sheets"`
	// DefaultAllowed starts the consent switch on: allowed, and the Sheet came into this very chat
	// (uploaded or attached here). It permits nothing; consent is still the sent message.
	DefaultAllowed bool `json:"default_allowed"`
	// Only a known limitation of the installed workbook profile. Omission
	// promises nothing about workspace flags or the tools offered to a run.
	StructuralEditsUnavailable bool `json:"structural_edits_unavailable,omitempty"`
	// HeadVersion, SavedAt and SavedByName name the Sheet's latest confirmed
	// revision, the one an agent would start from, allowed or not. They are
	// given only to a caller who may read that revision (not to Read or
	// Comment grantees, who see the shared version only).
	HeadVersion string `json:"head_version,omitempty"`
	SavedAt     string `json:"saved_at,omitempty"`
	SavedByName string `json:"saved_by_name,omitempty"`
	// CreatedByAgent: this chat's agent created the document here, so it may
	// change it in every later message while EditsOn. The owner turns that off
	// and on with PUT on the same path.
	CreatedByAgent bool  `json:"created_by_agent,omitempty"`
	EditsOn        *bool `json:"edits_on,omitempty"`
}

// craftNativeAgentEditsRequest turns the agent's edits of one document it
// created in this chat on or off.
type craftNativeAgentEditsRequest struct {
	ChatID  string `json:"chat_id"`
	Allowed *bool  `json:"allowed"`
}

type craftNativeAgentEditsResponse struct {
	CreatedByAgent bool `json:"created_by_agent"`
	EditsOn        bool `json:"edits_on"`
}

// craftAgentCreatedHere: this person's private chat is where its agent created
// the document, and whether the agent's edits of it are off.
func craftAgentCreatedHere(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, chat, user string) (created, off bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT c.edits_off_at IS NOT NULL FROM craft_agent_created_documents c
 JOIN artifact_project_origins o ON o.page_id=c.page_id AND o.workspace_id=c.workspace_id
 JOIN chats ch ON ch.id=o.chat_id AND ch.workspace_id=o.workspace_id AND ch.agent_id=o.agent_id AND ch.created_by=o.human_user_id AND ch.visibility='private'
 WHERE c.page_id=? AND c.workspace_id=? AND c.state='ready' AND o.chat_id=? AND o.human_user_id=?`, scope.ArtifactID, scope.WorkspaceID, chat, user).Scan(&off)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return err == nil, off, err
}

// setAgentAccess stores the owner's choice whether the agent may go on changing
// a document it created in this chat. Only the owner may call it. Turning edits
// back on takes their browser sign-in: a CLI token may be within the reach of
// the agent, which must never turn its own edits back on. Every save of a run reads the
// choice in its own transaction (chatRunMayChange), so off also stops a change
// already under way.
func (m *craftNativeHTTP) setAgentAccess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !m.enabled || m.pages == nil || m.clock == nil {
		replyError(w, 503, "native Craft unavailable")
		return
	}
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	var req craftNativeAgentEditsRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&req); err == nil && decoder.Decode(new(any)) != io.EOF {
		err = errors.New("one object expected")
	}
	if err != nil || req.Allowed == nil || !mooring.ValidWireIdentifier(req.ChatID) {
		replyError(w, 400, "chat_id and allowed are required")
		return
	}
	if *req.Allowed && source.Kind != AuthKindSession {
		replyCode(w, 403, "browser_only", "Turn the agent's edits back on in the browser. A token can only turn them off.")
		return
	}
	failed := func(err error) {
		replyInternalError(w, m.pages.logger, "save Craft agent edits", err)
	}
	tx, err := m.pages.db.BeginTx(r.Context(), nil)
	if err != nil {
		failed(err)
		return
	}
	defer tx.Rollback()
	ws := WorkspaceIDFromContext(r.Context())
	if _, err = tx.ExecContext(r.Context(), `UPDATE workspaces SET updated_at=updated_at WHERE id=?`, ws); err != nil {
		failed(err)
		return
	}
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	rec, err := m.pages.loadPageForRead(ctx, ws, r.PathValue("slug"))
	if err != nil {
		craftNativeHTTPError(w, errCraftNativeAccess)
		return
	}
	scope := mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: rec.ID}
	if _, err = m.pageAuthority(ctx, tx, source, scope, true); err != nil || rec.OwnerUserID != source.UserID || rec.OwnerCrewID != "" {
		craftNativeHTTPError(w, errCraftNativeAccess)
		return
	}
	created, off, err := craftAgentCreatedHere(ctx, tx, scope, req.ChatID, source.UserID)
	if err != nil {
		failed(err)
		return
	}
	if !created {
		replyCode(w, 404, "not_created_here", "This chat's agent did not create this document.")
		return
	}
	out := craftNativeAgentEditsResponse{CreatedByAgent: true, EditsOn: *req.Allowed}
	if off != *req.Allowed {
		writeJSON(w, 200, out) // already so
		return
	}
	var at any
	if !*req.Allowed {
		at = tsformat.Format(time.Now().UTC())
	}
	res, err := tx.ExecContext(ctx, `UPDATE craft_agent_created_documents SET edits_off_at=? WHERE page_id=? AND workspace_id=?`, at, scope.ArtifactID, ws)
	if err == nil {
		if n, rowsErr := res.RowsAffected(); rowsErr != nil || n != 1 {
			err = errors.Join(rowsErr, errors.New("agent edits not stored"))
		}
	}
	if err != nil {
		failed(err)
		return
	}
	notify, err := appendSettingsAudit(r.WithContext(ctx), tx, m.pages.journal, "artifact.agent_edits.update", "page", scope.ArtifactID,
		map[string]any{"chat_id": req.ChatID, "allowed": *req.Allowed})
	if err != nil {
		failed(err)
		return
	}
	if err = tx.Commit(); err != nil {
		failed(err)
		return
	}
	if notify != nil {
		notify()
	}
	writeJSON(w, 200, out)
}

// agentAccess is advice for the UI, never a permission: every agent call checks
// everything again on its own.
func (m *craftNativeHTTP) agentAccess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !m.enabled || m.pages == nil || m.clock == nil {
		replyError(w, 503, "native Craft unavailable")
		return
	}
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	chat := r.URL.Query().Get("chat_id")
	if !mooring.ValidWireIdentifier(chat) {
		replyError(w, 400, "chat_id is required")
		return
	}
	tx, err := m.pages.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyError(w, 503, "native Craft unavailable")
		return
	}
	defer tx.Rollback()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	ws := WorkspaceIDFromContext(ctx)
	rec, err := m.pages.loadPageForRead(ctx, ws, r.PathValue("slug"))
	if err != nil {
		craftNativeHTTPError(w, errCraftNativeAccess)
		return
	}
	scope := mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: rec.ID}
	proof, err := m.pageAuthority(ctx, tx, source, scope, false)
	if err != nil {
		craftNativeHTTPError(w, errCraftNativeAccess)
		return
	}
	out := craftNativeAgentAccessResponse{MaxSheets: 1}
	if out.Holder, err = m.agentAccessHolder(ctx, tx, scope, source.UserID); err != nil {
		replyError(w, 503, "native Craft unavailable")
		return
	}
	if proof.application != craftapps.Sheet && (m.agents == nil || !m.agents.chatRunAccepts(ctx, tx, ws, proof.application)) {
		out.Reason, out.Detail = CraftSheetReasonNotAttached, craftSheetDetailNotSheet
	} else if out.Reason, out.Detail, err = m.agentAccessRefusal(ctx, tx, scope, rec, source.UserID, chat, proof.application); err != nil {
		replyError(w, 503, "native Craft unavailable")
		return
	} else if out.Reason == "" && out.Holder != nil && out.Holder.Kind == "human" && !out.Holder.Mine {
		// Another person edits it now. The caller's own lease (they just opened the Sheet) does not
		// turn the chip off; the agent's acquire still answers holder_human
		// while that lease is held.
		out.Reason = CraftSheetReasonHolderHuman
	}
	created, off, err := craftAgentCreatedHere(ctx, tx, scope, chat, source.UserID)
	if err != nil {
		replyError(w, 503, "native Craft unavailable")
		return
	}
	if created {
		on := !off
		out.CreatedByAgent, out.EditsOn = true, &on
		if off && out.Reason == "" {
			out.Reason = CraftSheetReasonEditsOff
		}
	}
	out.Allowed = out.Reason == ""
	out.Message = craftSheetReasonText[out.Reason]
	if out.Reason == CraftSheetReasonEditsOff {
		out.Message = "You turned the agent's edits of this document off."
	} else if out.Detail == craftSheetDetailShareEdit {
		out.Message = "This agent can't change this document yet. Open Share and give it Edit."
	} else if !out.Allowed && proof.application != craftapps.Sheet {
		out.Message = "Agent edits are unavailable for this document in this chat."
		if out.Detail == craftSheetDetailNotSheet || out.Detail == craftSheetDetailWorkspaceFlag {
			out.Message = "Agent tools for this document are unavailable. Ask an administrator to check the application and workspace settings."
		}
	}
	if out.Allowed {
		// The chat is the caller's own private chat with the agent (checked above).
		var here int
		if err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM artifact_chat_refs WHERE chat_id=? AND page_id=? AND workspace_id=?)
 + (SELECT count(*) FROM artifact_message_refs WHERE chat_id=? AND page_id=? AND workspace_id=?)`, chat, rec.ID, ws, chat, rec.ID, ws).Scan(&here); err != nil {
			replyError(w, 503, "native Craft unavailable")
			return
		}
		if out.DefaultAllowed = here > 0; !out.DefaultAllowed {
			// The owner gave this agent Edit in Share.
			var agent string
			if err = tx.QueryRowContext(ctx, `SELECT agent_id FROM chats WHERE id=? AND workspace_id=?`, chat, ws).Scan(&agent); err != nil {
				replyError(w, 503, "native Craft unavailable")
				return
			}
			shared, err := m.pages.craftSharedDocuments(ctx, ws, source.UserID, agent, rec.ID)
			if err != nil {
				replyError(w, 503, "native Craft unavailable")
				return
			}
			out.DefaultAllowed = len(shared) == 1 && shared[0].Write
		}
	}
	if proof.application == craftapps.Sheet && proof.privateRead {
		if err = agentAccessHead(ctx, tx, scope, &out); err != nil {
			replyError(w, 503, "native Craft unavailable")
			return
		}
	}
	if out.Allowed && proof.application == craftapps.Sheet && out.HeadVersion != "" {
		// Resolve the same trusted profile as hostedGridCraftWorkbook, without
		// opening a worker or looking up workspace flags in this transaction.
		if q, ok := m.agents.documents.resolveDocument(proof.application, proof.pin); ok && q.application.Store.Format == mooring.NativeFormatWorkbook {
			p := q.profile
			out.StructuralEditsUnavailable = p.Application == craftapps.Sheet && p.Bundled && p.Workbook && !p.ChatSheetPreviewOnly && !p.GridCraftStructural
		}
	}
	writeJSON(w, 200, out)
}

// agentAccessHead fills the latest confirmed revision: its number, when and by
// whom it was saved, named the way the version history names its author.
func agentAccessHead(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, out *craftNativeAgentAccessResponse) error {
	var version int64
	var actor, at string
	err := tx.QueryRowContext(ctx, `SELECT h.latest_version, v.actor, v.created_at FROM artifact_version_heads h
JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version=h.latest_version
WHERE h.workspace_id=? AND h.page_id=? AND h.content_type='gridcraft'`, scope.WorkspaceID, scope.ArtifactID).Scan(&version, &actor, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	name := "Crewship"
	switch {
	case strings.HasPrefix(actor, "agent:"):
		name = "Agent"
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(name,''),'Agent') FROM agents WHERE id=? AND workspace_id=?`, strings.TrimPrefix(actor, "agent:"), scope.WorkspaceID).Scan(&name)
	case strings.HasPrefix(actor, "user:"):
		name = "User"
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(full_name,''),'User') FROM users WHERE id=?`, strings.TrimPrefix(actor, "user:")).Scan(&name)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	out.HeadVersion, out.SavedAt, out.SavedByName = strconv.FormatInt(version, 10), at, name
	return nil
}

// agentAccessRefusal follows a chat run's own chain in its order: the server,
// the message's admission, the run's binding. Nothing here may be wider than
// attachChatRunEntry; TestChatRunSheetScenarioWhoMayChangeTheSheet compares both.
func (m *craftNativeHTTP) agentAccessRefusal(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, rec *pageRecord, user, chat, app string) (reason, detail string, err error) {
	if app == craftapps.Sheet {
		if state, why := m.agents.ChatRunReadiness(); state != craftapps.StateReady {
			return CraftSheetReasonEngineFailed, string(why), nil
		}
		if profile, ok := m.agents.documents.application(craftapps.Sheet); ok && profile.ChatSheetPreviewOnly {
			return CraftSheetReasonPreviewOnly, "", nil
		}
	} else if !m.agents.enabled {
		return CraftSheetReasonEngineFailed, string(craftapps.ReasonAppDisabled), nil
	}
	if !m.pages.chatSheetModesOn(ctx, scope.WorkspaceID, rec.ID) {
		return CraftSheetReasonFeatureOff, craftSheetDetailWorkspaceFlag, nil
	}
	// The person's own private chat with one agent. A chat that is someone
	// else's, shared, or missing reads the same.
	receipt, err := chataudience.CaptureTrustedQuery(ctx, tx, chat, user, nil)
	if err != nil {
		return "", "", err
	}
	if receipt == nil || receipt.WorkspaceID != scope.WorkspaceID {
		return CraftSheetReasonNotAttached, craftSheetDetailChat, nil
	}
	var own int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM chats WHERE id=? AND workspace_id=? AND created_by=? AND agent_id=? AND visibility='private'`, chat, scope.WorkspaceID, user, receipt.AgentID).Scan(&own); err != nil {
		return "", "", err
	}
	if own != 1 {
		return CraftSheetReasonNotAttached, craftSheetDetailChat, nil
	}
	viewer, err := m.pages.delegableViewer(ctx, scope.WorkspaceID, user)
	if err != nil {
		return "", "", err
	}
	if ok, err := m.pages.delegableRead(ctx, scope.WorkspaceID, rec.ID, viewer); err != nil {
		return "", "", err
	} else if !ok {
		return CraftSheetReasonNotAttached, craftSheetDetailNotOwner, nil
	}
	var crew string
	err = tx.QueryRowContext(ctx, `SELECT a.crew_id FROM agents a JOIN crews c ON c.id=a.crew_id AND c.workspace_id=a.workspace_id AND c.deleted_at IS NULL WHERE a.id=? AND a.workspace_id=? AND a.deleted_at IS NULL AND a.expired_at IS NULL`, receipt.AgentID, scope.WorkspaceID).Scan(&crew)
	if errors.Is(err, sql.ErrNoRows) {
		return CraftSheetReasonNotAttached, craftSheetDetailAgent, nil
	}
	if err != nil {
		return "", "", err
	}
	if !m.pages.artifactChatSheetPolicyAllows(ctx, scope.WorkspaceID, crew) {
		return CraftSheetReasonAgentPolicy, "", nil
	}
	source, err := craftNativeHuman(ctx)
	if err != nil {
		return "", "", err
	}
	switch {
	case rec.OwnerUserID != user || rec.OwnerCrewID != "":
		return CraftSheetReasonNotAttached, craftSheetDetailNotOwner, nil
	case !craftNativePersonalSpace(rec, user):
		// Shared: only what the owner gave this agent in Share.
		shared, err := m.pages.craftSharedDocuments(ctx, scope.WorkspaceID, user, receipt.AgentID, rec.ID)
		if err != nil {
			return "", "", err
		}
		if len(shared) == 0 || !shared[0].Write {
			if opens, err := m.pages.craftShareOpensEdits(ctx, scope.WorkspaceID, user, rec); err != nil {
				return "", "", err
			} else if opens {
				return CraftSheetReasonNotAttached, craftSheetDetailShareEdit, nil
			}
		}
		if len(shared) == 0 {
			return CraftSheetReasonNotAttached, craftSheetDetailShared, nil
		}
		if !shared[0].Write {
			return CraftSheetReasonNotAttached, craftSheetDetailNoWrite, nil
		}
	}
	if _, err = m.pageAuthority(ctx, tx, source, scope, true); err != nil || !m.pages.humanAgentMayWrite(ctx, scope.WorkspaceID, rec.ID, user, receipt.AgentID) {
		return CraftSheetReasonNotAttached, craftSheetDetailNoWrite, nil
	}
	apps := m.apps.in(tx)
	for _, op := range []craftapps.Operation{craftAgentToolOperation("acquire"), craftAgentToolOperation("apply")} {
		if !apps.mode(ctx, craftapps.Agents).Allows(op) {
			return CraftSheetReasonEngineFailed, craftSheetDetailAgentsClosed + string(apps.reason(ctx, craftapps.Agents)), nil
		}
		if !apps.allows(ctx, craftapps.Sheet, op) {
			return CraftSheetReasonEngineFailed, string(apps.reason(ctx, craftapps.Sheet)), nil
		}
	}
	return "", "", nil
}

// agentAccessHolder reads the Sheet's live edit lease, or nil.
func (m *craftNativeHTTP) agentAccessHolder(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, user string) (*craftNativeAgentAccessHolder, error) {
	var actor, session, boot string
	var expires int64
	err := tx.QueryRowContext(ctx, `SELECT actor_id,session_id,boot_id,expires_ns FROM mooring_edit_leases WHERE page_id=? AND workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).Scan(&actor, &session, &boot, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	currentBoot, now, err := m.clock.Now()
	if err != nil {
		return nil, err
	}
	if actor == "" || session == "" || boot != currentBoot || int64(now) >= expires {
		return nil, nil
	}
	if strings.HasPrefix(actor, "agent:") {
		return &craftNativeAgentAccessHolder{Kind: "agent"}, nil
	}
	return &craftNativeAgentAccessHolder{Kind: "human", Mine: actor == "user:"+user}, nil
}
