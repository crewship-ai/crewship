package api

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// "Ask in chat" from an artifact.
//
// A question carries the artifact as page_context. An agent with its own live
// grant answers it as before (ResolvePageChatContext). Without one, the
// person may still ask about what they can read themselves: in their own
// private chat with the agent, where the workspace lets agents use artifacts
// there (the same flag, instance switch and crew policy as every other chat
// run), that one message's run reads that one artifact, never above the
// person's reach as an ordinary member, and never changes it. Nothing is
// granted to the agent and no policy default changes.
//
// The message's artifact is kept in craft_agent_message_documents (source
// open_document: what the message is about, read only), which goes with the
// message and its chat.

// Why no agent can read the artifact for this person (pageAskWire.Reason).
const (
	pageAskAccessOff   = "agent_access_off"
	pageAskPolicy      = "agent_policy"
	pageAskUnsupported = "unsupported"
	pageAskPersonal    = "personal_only"
	pageAskRoleOnly    = "role_only"
	pageAskNoAgents    = "no_agents"
)

type pageAskAgentWire struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// pageAskWire tells the caller, before they ask, which agents would be able
// to read this page from the caller's own new chat. It is advice: the send
// and every read of the run check again.
type pageAskWire struct {
	Agents []pageAskAgentWire `json:"agents"`
	Reason string             `json:"reason,omitempty"`
}

// pageAskOpen says whether the person may hand this artifact, read only, to
// an agent in their own private chat. reason is "" when they may. The crew's
// policy is a separate check (pageAskCrewAllowed).
func (h *PageHandler) pageAskOpen(ctx context.Context, workspace, userID string, rec *pageRecord) (craft bool, reason string, err error) {
	q := h.pageAuthReader(ctx)
	var app string
	switch err = q.QueryRowContext(ctx, `SELECT application_id FROM craft_native_documents WHERE workspace_id=? AND page_id=?`, workspace, rec.ID).Scan(&app); {
	case err == nil:
		craft = true
		if !craftMessageDocumentOpenFor(ctx, q, h.instanceAgents, workspace, rec.ID) {
			return craft, pageAskAccessOff, nil
		}
		// As chatRunAccepts: a Sheet always, any other application by its flag.
		if app != craftapps.Sheet {
			on, err := featureflags.IsEnabledWith(ctx, q, workspace, craftagent.FlagKey(app))
			if err != nil {
				return craft, "", err
			}
			if !on {
				return craft, pageAskAccessOff, nil
			}
		}
		// The Craft agent tools open a document of the person's own space only.
		if !craftNativePersonalSpace(rec, userID) {
			return craft, pageAskPersonal, nil
		}
	case errors.Is(err, sql.ErrNoRows):
		if !rec.HasDocument && !h.artifactRunFamilyEnabled(ctx, workspace, rec.ID) {
			return craft, pageAskUnsupported, nil
		}
		if !h.artifactRunModesOn(ctx, workspace) {
			return craft, pageAskAccessOff, nil
		}
	default:
		return craft, "", err
	}
	viewer, err := h.delegableViewer(ctx, workspace, userID)
	if err != nil {
		return craft, "", err
	}
	ok, err := h.delegableRead(ctx, workspace, rec.ID, viewer)
	if err != nil {
		return craft, "", err
	}
	if !ok {
		return craft, pageAskRoleOnly, nil
	}
	return craft, "", nil
}

// pageAskCrewAllowed is the workspace policy ceiling the run itself is held to.
func (h *PageHandler) pageAskCrewAllowed(ctx context.Context, workspace, crew string, craft bool) bool {
	if crew == "" {
		return false
	}
	if craft {
		return h.artifactChatSheetPolicyAllows(ctx, workspace, crew)
	}
	return h.artifactScopedPolicyAllows(ctx, workspace, crew)
}

// admitPageAsk checks the question's artifact against the sending person and,
// when message is set, records it for that message's run. Every refusal is
// chatbridge.ErrPageChatAccess, so none tells that a page exists.
func (h *PageHandler) admitPageAsk(ctx context.Context, receipt *chataudience.Receipt, message, slug string) (*pageRecord, error) {
	denied := chatbridge.ErrPageChatAccess
	if receipt == nil || slug == "" || len(slug) > 128 ||
		InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return nil, denied
	}
	if user := UserFromContext(ctx); user != nil && user.ID != receipt.UserID {
		return nil, denied
	}
	ctx = withDelegationUser(context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID), receipt.UserID)
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if message != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE workspace_members SET role=role WHERE workspace_id=? AND user_id=?`, receipt.WorkspaceID, receipt.UserID); err != nil {
			return nil, err
		}
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if current, err := chataudience.RevalidateOriginalUserQuery(ctx, tx, receipt); err != nil || current == nil {
		return nil, denied
	}
	if !ownPrivateChatMessage(ctx, tx, receipt, message) {
		return nil, denied
	}
	var crew string
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(crew_id,'') FROM agents WHERE id=? AND workspace_id=? AND deleted_at IS NULL AND expired_at IS NULL`, receipt.AgentID, receipt.WorkspaceID).Scan(&crew); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, denied
		}
		return nil, err
	}
	rec, err := h.loadPageForRead(ctx, receipt.WorkspaceID, slug)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, denied
	}
	if err != nil {
		return nil, err
	}
	craft, reason, err := h.pageAskOpen(ctx, receipt.WorkspaceID, receipt.UserID, rec)
	if err != nil {
		return nil, err
	}
	if reason != "" || !h.pageAskCrewAllowed(ctx, receipt.WorkspaceID, crew, craft) {
		return nil, denied
	}
	if message == "" {
		return rec, nil
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,created_at)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(message_id,workspace_id) DO NOTHING`,
		message, receipt.WorkspaceID, receipt.ChatID, receipt.UserID, rec.ID, craftMessageDocumentOpen, tsformat.Format(time.Now().UTC())); err != nil {
		return nil, err
	}
	// An exact retry is the same artifact; another one for this message is not.
	asked, err := messageAsksAbout(ctx, tx, receipt.WorkspaceID, receipt.ChatID, receipt.UserID, message, rec.ID)
	if err != nil {
		return nil, err
	}
	if !asked {
		return nil, denied
	}
	return rec, tx.Commit()
}

// messageAsksAbout: the person's message in this chat is about this page.
func messageAsksAbout(ctx context.Context, q pageAuthQueryer, workspace, chat, user, message, page string) (bool, error) {
	if message == "" {
		return false, nil
	}
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM craft_agent_message_documents WHERE message_id=? AND workspace_id=? AND chat_id=? AND human_user_id=? AND page_id=? AND source=?`,
		message, workspace, chat, user, page, craftMessageDocumentOpen).Scan(&n)
	return n == 1, err
}

// ResolvePageAsk admits a question about an artifact the agent holds no grant
// on, with the asking person's own read access.
func (h *PageHandler) ResolvePageAsk(ctx context.Context, receipt *chataudience.Receipt, slug string) (chatbridge.PageChatContext, error) {
	rec, err := h.admitPageAsk(ctx, receipt, "", slug)
	if err != nil {
		return chatbridge.PageChatContext{}, err
	}
	return h.pageChatContextOf(ctx, receipt.WorkspaceID, rec), nil
}

// RecordPageAsk binds the stored message to its artifact, checked again.
func (h *PageHandler) RecordPageAsk(ctx context.Context, receipt *chataudience.Receipt, message, pageID string) error {
	if message == "" || !artifactRefID.MatchString(pageID) {
		return chatbridge.ErrPageChatAccess
	}
	_, err := h.admitPageAsk(ctx, receipt, message, "@"+pageID)
	return err
}

// pageAskFor lists the agents the caller could ask about rec in a new chat.
// The agent of the chat the artifact came from is first.
func (h *PageHandler) pageAskFor(ctx context.Context, workspace, userID string, rec *pageRecord) (pageAskWire, error) {
	out := pageAskWire{Agents: []pageAskAgentWire{}}
	craft, reason, err := h.pageAskOpen(ctx, workspace, userID, rec)
	if err != nil {
		return out, err
	}
	grants, err := h.loadPageGrantRecords(ctx, workspace, rec)
	if err != nil {
		return out, err
	}
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `SELECT a.id,a.slug,a.name,COALESCE(a.crew_id,'') FROM agents a
 JOIN workspace_members wm ON wm.workspace_id=a.workspace_id AND wm.user_id=?
 WHERE a.workspace_id=? AND a.deleted_at IS NULL AND a.expired_at IS NULL AND a.status<>'PENDING_REVIEW'
   AND (wm.access_mode='trusted' OR EXISTS(SELECT 1 FROM live_access_grants g WHERE g.member_id=wm.id AND g.resource_kind='agent' AND g.agent_id=a.id AND g.operation='chat'))
 ORDER BY EXISTS(SELECT 1 FROM artifact_project_origins o WHERE o.page_id=? AND o.workspace_id=a.workspace_id AND o.agent_id=a.id AND o.human_user_id=wm.user_id) DESC, lower(a.name), a.id`,
		userID, workspace, rec.ID)
	if err != nil {
		return out, err
	}
	type candidate struct {
		pageAskAgentWire
		crew string
	}
	var all []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.ID, &c.Slug, &c.Name, &c.crew); err != nil {
			rows.Close()
			return out, err
		}
		all = append(all, c)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	crews := map[string]bool{}
	for _, c := range all {
		allowed := len(pageAccessAgentPaths(c.ID, grants)) > 0
		if !allowed && reason == "" {
			known := false
			if allowed, known = crews[c.crew]; !known {
				allowed = h.pageAskCrewAllowed(ctx, workspace, c.crew, craft)
				crews[c.crew] = allowed
			}
		}
		if allowed {
			out.Agents = append(out.Agents, c.pageAskAgentWire)
		}
	}
	if len(out.Agents) == 0 {
		switch {
		case len(all) == 0:
			out.Reason = pageAskNoAgents
		case reason != "":
			out.Reason = reason
		default:
			out.Reason = pageAskPolicy
		}
	}
	return out, nil
}
