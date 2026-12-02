package api

import (
	"context"
	"strings"

	"github.com/crewship-ai/crewship/internal/inbox"
)

// AskFollowuper turns an answered ask_person question into the agent's next
// turn exactly once. The chat bridge implements it (chatbridge.AskAnswered).
type AskFollowuper interface {
	AskAnswered(ctx context.Context, chatID, escalationID, userID, question, answer string) error
}

// SetAskFollowup wires the bridge. Without it an answer is only stored, as
// before: the chat card still sends the follow-up itself.
func (r *Router) SetAskFollowup(f AskFollowuper) {
	if r.queryHandler == nil {
		return
	}
	if f == nil {
		r.queryHandler.askFollowup.Store(nil)
		return
	}
	r.queryHandler.askFollowup.Store(&f)
}

// afterAskPersonAnswered runs after a person's answer to a TEXT escalation
// committed (ResolveEscalation; the chat card's answer route reuses it, and
// the Inbox answers through it). For an ask_person question tied to a chat it
// hands the answer to the bridge, which delivers "<question> — <answer>" as
// the answerer's next message unless the chat card already sent it.
func (h *QueryHandler) afterAskPersonAnswered(ctx context.Context, workspaceID, escalationID, action string) {
	f := h.askFollowup.Load()
	if f == nil || action != "approve" {
		return
	}
	s, err := readTextDecision(ctx, h.db, escalationID, workspaceID)
	if err != nil || s.Chat == "" || s.Status != "RESOLVED" || s.Actor == "" || strings.TrimSpace(s.Resolution) == "" {
		return
	}
	if _, ok := parseAskPersonMetadata(s.Metadata); !ok {
		return
	}
	// The question exactly as the chat card shows it (escalationDecision), so
	// the text matches the card's own send of the same answer.
	question := truncate(inbox.RedactSecrets(s.Reason), 240)
	if err := (*f).AskAnswered(context.WithoutCancel(ctx), s.Chat, s.ID, s.Actor, question, s.Resolution); err != nil {
		h.logger.Warn("ask_person answer not handed to the chat", "escalation_id", escalationID, "chat_id", s.Chat, "error", err)
	}
}
