package api

import (
	"context"
	"database/sql"
	"strings"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/inbox"
)

// askFollowupAuthor picks who the follow-up turn is sent as. The queued turn
// runs as its author, so the author must be in the chat's audience: the
// answerer when they are (the chat card, or an Inbox answer by a member of
// the chat), otherwise the chat's owner, with the answerer named in the
// text. A MANAGER answering in the Inbox on a member's private chat is not in
// that chat; sending as them would fail at the run and leave the follow-up
// stuck. ok is false when neither may post there.
func (h *QueryHandler) askFollowupAuthor(ctx context.Context, chatID, answerer, answer string) (author, text string, ok bool) {
	if in, err := chataudience.CanReadTrusted(ctx, h.db, chatID, answerer); err == nil && in {
		return answerer, answer, true
	}
	var owner sql.NullString
	if err := h.db.QueryRowContext(ctx, `SELECT created_by FROM chats WHERE id = ?`, chatID).Scan(&owner); err != nil || !owner.Valid || owner.String == "" || owner.String == answerer {
		return "", "", false
	}
	if in, err := chataudience.CanReadTrusted(ctx, h.db, chatID, owner.String); err != nil || !in {
		return "", "", false
	}
	var name string
	_ = h.db.QueryRowContext(ctx, `SELECT COALESCE(TRIM(full_name), '') FROM users WHERE id = ?`, answerer).Scan(&name)
	if name == "" {
		name = "another workspace member"
	}
	return owner.String, strings.TrimSpace(answer) + " (answered by " + name + ")", true
}

// AskFollowuper turns an answered ask_person question into the agent's next
// turn exactly once. The chat bridge implements it (chatbridge.AskAnswered).
type AskFollowuper interface {
	AskAnswered(ctx context.Context, chatID, escalationID, userID, answeredBy, question, answer string, credential *auth.OriginalCredential, scoped bool) error
}

// SetAskFollowup wires the bridge. Without it an answer is only stored, as
// before: the chat card still sends the follow-up itself.
func (r *Router) SetAskFollowup(f AskFollowuper) {
	if r.pages != nil {
		r.pages.contentFollowup.Store(nil)
		if next, ok := f.(ContentFollowuper); ok {
			r.pages.contentFollowup.Store(&next)
		}
	}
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
	author, answer, ok := h.askFollowupAuthor(ctx, s.Chat, s.Actor, s.Resolution)
	if !ok {
		h.logger.Warn("ask_person answer not handed to the chat: neither the answerer nor the chat's owner may post there", "escalation_id", escalationID, "chat_id", s.Chat)
		return
	}
	// The answerer's original credential: it fences the follow-up only when
	// the answerer is also its author. An answer given for the chat's owner
	// is queued for the owner's own "Send now". So is an answer given with a
	// limited (scoped) token: like chat start, steering and the socket, a
	// queued run never takes on such a token's authority, even when its
	// scopes include workspace:admin.
	if err := (*f).AskAnswered(context.WithoutCancel(ctx), s.Chat, s.ID, author, s.Actor, question, answer, auth.OriginalCredentialFromContext(ctx), limitedChatToken(ctx)); err != nil {
		h.logger.Warn("ask_person answer not handed to the chat", "escalation_id", escalationID, "chat_id", s.Chat, "error", err)
	}
}
