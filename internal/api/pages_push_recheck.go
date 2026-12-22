package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// pagePushRefusal says why a push may not be stored. code is set for a refusal
// that is not about the producer; the page's owner is told only about those
// that are.
type pagePushRefusal struct{ code, reason string }

// unattendedPushMay decides a push without a person: the caller is the host, or
// a live run of the agent (run, when its token named one); a routine writes as
// itself, unless a question about this page started it, and an agent that answers
// one, or does work that came from the answer, does not write the page; and the
// caller is the panel's producer or holds a grant.
func (h *PageHandler) unattendedPushMay(ctx context.Context, req internalPagePush, run string, rec *pageRecord, panel *panelRecord) (*pagePushRefusal, error) {
	live, err := h.agentCallLive(ctx, req.WorkspaceID, req.AgentID, run)
	if err != nil {
		return nil, err
	}
	if !live {
		return &pagePushRefusal{code: errCodeNoLiveRun, reason: pageNoLiveRunText}, nil
	}
	asking, err := h.pageQuestionRoutine(ctx, req.WorkspaceID, runauthority.OriginIDFromContext(ctx), req.AuthorRunID, rec.ID)
	if err != nil {
		return nil, err
	}
	if !asking {
		routine, err := h.runRoutineSlug(ctx, req.WorkspaceID, req.AuthorRunID)
		if err != nil {
			return nil, err
		}
		if routine == "" {
			if asking, err = h.pageQuestionLive(ctx, req.WorkspaceID, req.CrewID, req.AgentID, run, rec.ID); err != nil {
				return nil, err
			}
		}
	}
	if asking {
		return &pagePushRefusal{code: "question_read_only", reason: pageQuestionReadOnlyText}, nil
	}
	// §7.1 rule 4 / §7.1b rule 3.
	allowed, reason, err := h.mayProduceUnattended(ctx, req, rec, panel)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return &pagePushRefusal{reason: reason}, nil
	}
	return nil, nil
}

// replyUnattendedPushRefused answers a refused push. It must not run inside the
// push's transaction: the owner is told on another connection.
func (h *PageHandler) replyUnattendedPushRefused(w http.ResponseWriter, r *http.Request, req internalPagePush, rec *pageRecord, panel *panelRecord, refusal *pagePushRefusal) {
	if refusal.code != "" {
		replyCode(w, http.StatusForbidden, refusal.code, refusal.reason)
		return
	}
	h.reportUnauthorisedRoutinePush(r, req, rec, panel, refusal.reason)
	replyError(w, http.StatusForbidden, refusal.reason)
}

// pagePushCallingRun is the agent run a push's token names. A container never
// names a routine run, so what it wrote into author_run_id is dropped.
func (h *PageHandler) pagePushCallingRun(r *http.Request, req *internalPagePush) string {
	if internalTokenIsMaster(r.Context()) {
		return ""
	}
	req.AuthorRunID = ""
	return h.projectAgentCallingRun(r, req.WorkspaceID, req.CrewID, strings.TrimSpace(req.AgentID))
}
