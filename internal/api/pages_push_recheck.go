package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// A panel push decides its authority twice, like every other page write
// (pages_write_authority.go): once before it does any work, and once more in
// the transaction that stores the payload. In between the grant, the person,
// the agent's run or the panel itself may be gone.

// pagePushRefusal says why a push may not be stored. code is set for a refusal
// that is not about the producer; the page's owner is told only about those
// that are.
type pagePushRefusal struct{ code, reason string }

const pagePushChangedText = "the panel changed while the data was on its way, so nothing was stored; read the page and send the data again"

// errPagePushChanged: the panel is gone, or takes another kind of data than the
// payload was checked against.
var errPagePushChanged = errors.New("page panel changed during a push")

// pagePushPanel reads the page and the pushed panel through tx. The returned
// context carries tx, so that the producer rules evaluated with it see the
// state this transaction commits against.
func (h *PageHandler) pagePushPanel(ctx context.Context, tx *sql.Tx, workspace string, rec *pageRecord, panel *panelRecord) (context.Context, *pageRecord, *panelRecord, error) {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	live, err := h.loadPage(ctx, workspace, "@"+rec.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil, nil, errPagePushChanged
	}
	if err != nil {
		return ctx, nil, nil, err
	}
	panels, err := h.loadPanels(ctx, workspace, rec.ID)
	if err != nil {
		return ctx, nil, nil, err
	}
	for _, p := range panels {
		if p.RowID == panel.RowID && p.Schema == panel.Schema {
			return ctx, live, p, nil
		}
	}
	return ctx, nil, nil, errPagePushChanged
}

// replyPagePushUnread ends the transaction and answers a second check that
// could not be made.
func (h *PageHandler) replyPagePushUnread(w http.ResponseWriter, tx *sql.Tx, err error) {
	_ = tx.Rollback()
	if errors.Is(err, errPagePushChanged) {
		replyCode(w, http.StatusConflict, "panel_changed", pagePushChangedText)
		return
	}
	replyInternalError(w, h.logger, "authorize panel push", err)
}

// personPushLive repeats PushData's decision in the transaction that stores it.
func (h *PageHandler) personPushLive(ctx context.Context, tx *sql.Tx, workspace, user string, rec *pageRecord, panel *panelRecord) (*pagePushRefusal, error) {
	ctx, rec, panel, err := h.pagePushPanel(ctx, tx, workspace, rec, panel)
	if err != nil {
		return nil, err
	}
	if _, err := h.liveContentHumanRole(ctx, workspace, user); errors.Is(err, sql.ErrNoRows) {
		return &pagePushRefusal{reason: "you are no longer an active member of this workspace"}, nil
	} else if err != nil {
		return nil, err
	}
	if ok, reason := h.mayProduceByHand(ctx, workspace, user, rec, panel); !ok {
		return &pagePushRefusal{reason: reason}, nil
	}
	return nil, nil
}

// webhookPushLive repeats FireWebhook's decision in the transaction that stores
// it. A token revoked meanwhile, or gone with its panel, is sql.ErrNoRows.
func (h *PageHandler) webhookPushLive(ctx context.Context, tx *sql.Tx, token string, bind *pageWebhookBinding, rec *pageRecord, panel *panelRecord) (*pagePushRefusal, error) {
	if _, err := h.resolvePageWebhookToken(context.WithValue(ctx, pageAuthReaderKey{}, tx), token); err != nil {
		return nil, err
	}
	ctx, rec, panel, err := h.pagePushPanel(ctx, tx, bind.WorkspaceID, rec, panel)
	if err != nil {
		return nil, err
	}
	if ok, reason := h.webhookIssuerMayProduce(ctx, bind, rec, panel); !ok {
		return &pagePushRefusal{reason: reason}, nil
	}
	return nil, nil
}

// unattendedPushMay decides a push without a person: the caller is the host, or
// a live run of the agent (run, when its token named one); a routine writes as
// itself, unless a question about this page started it, and an agent that answers
// one, or does work that came from the answer, does not write the page; and the
// caller is the panel's producer or holds a grant. PushDataInternal
// asks it before the work and again in its transaction.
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
