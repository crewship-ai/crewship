package api

import (
	"context"
	"net/http"
)

// A private Craft document stays private when its owner lets one named agent
// work with it (Share): people, crews and the workspace still get nothing, and
// the agent reaches it only in its owner's own private chat with it. Every
// other grant on a private page is refused as before.

const privateAudienceRefusal = "private artifact audience requires explicit publication; ordinary grants cannot widen it"

// privateAgentPage: a private Craft document in its owner's own space.
func privateAgentPage(rec *pageRecord) bool {
	return rec != nil && rec.PrivateAudience && rec.NativeCraftApplication != "" && craftNativePersonalSpace(rec, rec.OwnerUserID)
}

// privateAgentShare answers a grant change on a private page and reports
// whether it may go on: only the owner, signed in in the browser, and only for
// a named agent. A page that is not private passes.
func (h *PageHandler) privateAgentShare(w http.ResponseWriter, r *http.Request, rec *pageRecord, user *AuthUser, subjectType, level string) bool {
	switch kind, _ := r.Context().Value(ctxAuthKind).(string); {
	case !rec.PrivateAudience:
		return true
	case !privateAgentPage(rec) || subjectType != pageSubjectAgent || level == pageGrantProduce:
		replyError(w, http.StatusConflict, privateAudienceRefusal)
	case rec.OwnerUserID != user.ID:
		replyError(w, http.StatusForbidden, "only its owner may change which agents work with a private document")
	case kind != AuthKindSession:
		replyCode(w, http.StatusForbidden, "browser_only", "Change which agents work with a private document in the browser.")
	default:
		return true
	}
	return false
}

// ownerChatAgentGrants are agentGrants for a run in the human's own private
// chat with the agent. Only there does the grant on a private document count,
// and only when its present owner, who is that human, issued it.
func (h *PageHandler) ownerChatAgentGrants(ctx context.Context, a *artifactRunAuthority, rec *pageRecord) ([]pageGrant, error) {
	if !rec.PrivateAudience {
		return h.agentGrants(ctx, a.WorkspaceID, rec, a.AgentID)
	}
	if !privateAgentPage(rec) || rec.OwnerUserID != a.HumanUserID || !h.ownerChatRun(ctx, a) {
		return nil, nil
	}
	return h.privateAgentGrants(ctx, a.WorkspaceID, rec, a.AgentID)
}

// privateAgentGrants does not look at the chat: its callers do.
func (h *PageHandler) privateAgentGrants(ctx context.Context, workspace string, rec *pageRecord, agent string) ([]pageGrant, error) {
	return h.livePageGrants(ctx, workspace, rec, func(g pageGrantRecord) bool {
		return g.SubjectType == pageSubjectAgent && g.SubjectID == agent && g.GrantedBy == rec.OwnerUserID
	})
}

// ownerChatRun: the run answers a message its human wrote themselves in their
// own private chat with this agent. Work handed on by another agent, a routine,
// a schedule or a webhook is not that, whoever it runs for.
func (h *PageHandler) ownerChatRun(ctx context.Context, a *artifactRunAuthority) bool {
	if a == nil || a.Unattended {
		return false
	}
	var n int
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT count(*) FROM chats c JOIN conversation_messages m ON m.session_id=c.id AND m.id=? AND m.role='user' AND m.author_user_id=c.created_by AND m.agent_id=c.agent_id
 WHERE c.id=? AND c.workspace_id=? AND c.created_by=? AND c.agent_id=? AND c.visibility='private' AND COALESCE(c.mode,'CHAT')='CHAT' AND COALESCE(c.origin,'') NOT IN ('AGENT','ROUTINE','CRON','WEBHOOK')`,
		a.MessageID, a.ChatID, a.WorkspaceID, a.HumanUserID, a.AgentID).Scan(&n)
	return err == nil && n == 1
}
