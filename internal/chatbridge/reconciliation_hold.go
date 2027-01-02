package chatbridge

import (
	"context"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A turn refused because the agent or the chat is busy usually waits for
// something that ends by itself. A work item parked for reconciliation does
// not: the server lost track of its run (a restart while the runtime may
// still exist), and a person must check it. The refusal then names the item
// and the commands that show and end it, instead of "send it again once the
// agent is free" (doctor 2.0, links to the truth).

// reconciliationHolds is the part of the work store that names such an item.
// The ledger implements it; a ChatLedger without it (tests) gives no hint.
type reconciliationHolds interface {
	AgentReconciliationHold(ctx context.Context, agentID string) (*work.ReconciliationHold, error)
	SessionReconciliationHold(ctx context.Context, sessionID string) (*work.ReconciliationHold, error)
}

// reconciliationHold returns the item parked for reconciliation that holds
// chatID's session (session) or agentID's run slot, or nil.
func (b *Bridge) reconciliationHold(ctx context.Context, agentID, chatID string, session bool) *work.ReconciliationHold {
	b.ledger.mu.Lock()
	l := b.ledger.ledger
	b.ledger.mu.Unlock()
	holds, ok := l.(reconciliationHolds)
	if !ok {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerProbeTimeout)
	defer cancel()
	var h *work.ReconciliationHold
	var err error
	if session {
		h, err = holds.SessionReconciliationHold(probeCtx, chatID)
	} else {
		h, err = holds.AgentReconciliationHold(probeCtx, agentID)
	}
	if err != nil {
		b.logger.Warn("read reconciliation hold failed", "agent_id", agentID, "chat_id", chatID, "error", err)
		return nil
	}
	return h
}

// reconciliationNextStep names what userID can do about h. It names only
// commands that user can run: `crewship work get` reads any item but a
// restricted workflow's (admins only), and `crewship chat stop` ends a chat
// turn for the person who sent its message or a workspace admin.
func reconciliationNextStep(h *work.ReconciliationHold, userID string) string {
	if h.AdminOnly {
		return "Ask a workspace admin to check work item " + h.WorkID + "."
	}
	step := fmt.Sprintf("Check it with `crewship work get %s`", h.WorkID)
	if !h.HostChat || h.SessionID == "" {
		return step + "."
	}
	if userID != "" && userID == h.AuthorizedBy {
		return step + fmt.Sprintf(", or stop it with `crewship chat stop %s`. ", h.SessionID) + ifStopFails
	}
	return step + fmt.Sprintf(". The person who sent its message or a workspace admin can stop it with `crewship chat stop %s`. ", h.SessionID) + ifStopFails
}

// ifStopFails: a stop may have ended the agent without proof that nothing of it
// is left. Another stop cannot prove it, the end of the crew's container does.
const ifStopFails = "If that does not end it, stop the crew, wait until this work is closed, and only then start the crew. That also ends what else works in it."

// heldNotice is what userID sees when h holds the agent (session false) or
// this chat's previous turn (session true). saved says the message was kept
// as not run.
func heldNotice(h *work.ReconciliationHold, userID string, session, saved bool) string {
	what := "The agent is held by a run the server lost track of"
	if session {
		what = "The previous turn in this chat is held by a run the server lost track of"
	}
	lead := ""
	if saved {
		lead = "Your message was saved but did not run. "
	}
	return lead + what + " (work item " + h.WorkID + ", waiting for reconciliation). It may not free itself. " +
		reconciliationNextStep(h, userID) + " Then send your message again."
}

// withReconciliationHold wraps a busy refusal so the sender sees heldNotice.
// Any other refusal is returned unchanged.
func withReconciliationHold(refusal error, h *work.ReconciliationHold, userID string, session bool) error {
	if h == nil || refusal == nil || !errors.Is(refusal, ws.ErrAgentBusy) {
		return refusal
	}
	var saved *ws.MessageNotRun
	return &ws.HeldForReconciliation{WorkID: h.WorkID, Notice: heldNotice(h, userID, session, errors.As(refusal, &saved)), Err: refusal}
}
