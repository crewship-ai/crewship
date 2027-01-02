package chatbridge

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// The turn an answered ask_person question starts (B6 follow-up).
//
// An agent that asked with ask_person ended its turn (internal/sidecar/
// ask_person_mcp.go). Its answer must reach it as the next user message,
// "<question> — <answer>", exactly once, whether the person answered in the
// chat card or in the Inbox. The answer route calls AskAnswered after the
// escalation is resolved:
//
//   - the follow-up is recorded once per question (escalation id), so a
//     repeated or replayed answer adds nothing;
//   - for a grace period the chat card may send the same text itself (it
//     does so right after saving); that send marks the follow-up delivered;
//   - otherwise the server claims it and puts the message in the chat's
//     queue as the person who answered, through the queue's ordinary
//     auto-run path: it starts at once when the chat is idle, or after the
//     current run.

// askFollowupGrace is how long the server leaves an answer for the chat card
// to deliver. A var so tests can shorten it.
var askFollowupGrace = 5 * time.Second

// AskAnswerMessage is the user message an answer becomes, the same text the
// chat card sends (askAnswerMessage in components/features/chat/v5/cards).
func AskAnswerMessage(question, answer string) string {
	return strings.TrimSpace(question) + " — " + strings.TrimSpace(answer)
}

// AskAnswered records the follow-up of a resolved ask_person question and
// schedules its delivery. Calling it again for the same question is a no-op.
//
// userID is the follow-up's author; answeredBy is who answered. credential is
// the original credential the answer request was authenticated with. When the
// author answered, the follow-up resumes fenced on that credential (or, with
// none, on the author's authority as resolved now). When someone else answered
// for the chat's owner (a MANAGER in the Inbox), or the credential is not the
// author's, nothing of the author's is used: the follow-up is queued without
// a receipt and waits for the author's own "Send now", so another person's
// words never run as the owner.
//
// scoped reports that the answer was authenticated with a limited (scoped)
// token. Such a token's authority is never carried into a queued run, as chat
// start, steering and the socket refuse it, so that follow-up is also queued
// without a receipt and waits for the author's own "Send now".
func (b *Bridge) AskAnswered(ctx context.Context, chatID, escalationID, userID, answeredBy, question, answer string, credential *auth.OriginalCredential, scoped bool) error {
	if b.queue == nil || strings.TrimSpace(answer) == "" {
		return nil
	}
	authority := ""
	if !scoped && answeredBy == userID && (credential == nil || credential.UserID == userID) {
		authority = encodeAuthority(b.currentAuthority(ctx, userID, chatID, credential))
	}
	added, err := b.queue.AddAskFollowup(ctx, chatqueue.AskFollowup{EscalationID: escalationID, ChatID: chatID, UserID: userID, Content: AskAnswerMessage(question, answer), Authority: authority})
	if err != nil || !added {
		return err
	}
	grace := askFollowupGrace
	go func() {
		time.Sleep(grace)
		b.SweepAskFollowups(context.Background())
	}()
	return nil
}

// askAnswerSent marks a client-sent answer text as delivered.
func (b *Bridge) askAnswerSent(chatID, content string) {
	if b.queue == nil {
		return
	}
	text := strings.TrimSpace(content)
	if !strings.Contains(text, " — ") {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if _, err := b.queue.MarkAskFollowupSent(ctx, chatID, text); err != nil {
		b.logger.Warn("cannot mark an ask_person answer as delivered", "chat_id", chatID, "error", err)
	}
}

// SweepAskFollowups queues every follow-up whose grace has passed and that
// no client delivered. It returns how many it queued.
func (b *Bridge) SweepAskFollowups(ctx context.Context) int {
	if b.queue == nil {
		return 0
	}
	due, err := b.queue.DueAskFollowups(ctx, time.Now().Add(-askFollowupGrace), 50)
	if err != nil {
		b.logger.Warn("cannot list ask_person follow-ups", "error", err)
		return 0
	}
	queued := 0
	for _, f := range due {
		if b.queueFollowup(ctx, f) {
			queued++
		}
	}
	return queued
}

// queueFollowup puts one follow-up in its chat's queue and reports whether it
// did. The claim and the queue item commit together; a chat whose queue
// already holds the card's own send of this answer gets nothing more.
func (b *Bridge) queueFollowup(ctx context.Context, f chatqueue.AskFollowup) bool {
	item, claimed, err := b.queue.QueueAskFollowup(ctx, f)
	if err != nil {
		// Still pending: retry on a later sweep, with backoff.
		if !errors.Is(err, chatqueue.ErrQueueFull) {
			b.logger.Warn("cannot queue an ask_person answer", "chat_id", f.ChatID, "escalation_id", f.EscalationID, "error", err)
		}
		if derr := b.queue.DeferAskFollowup(ctx, f.EscalationID); derr != nil {
			b.logger.Warn("cannot schedule an ask_person answer retry", "escalation_id", f.EscalationID, "error", derr)
		}
		return false
	}
	if !claimed || item.ID == "" {
		return false
	}
	b.broadcastQueue(f.ChatID)
	b.drainUnlessBusy(f.ChatID)
	return true
}

// ContentAuthority is the person's authority receipt for the turn that follows
// their permission to add content to a page. It is empty when the turn could
// not start by itself: there is no queue, or the authority cannot be read now.
func (b *Bridge) ContentAuthority(ctx context.Context, chatID, userID string, credential *auth.OriginalCredential) string {
	if b.queue == nil {
		return ""
	}
	return encodeAuthority(b.currentAuthority(ctx, userID, chatID, credential))
}

// ContentAllowed queues the agent's next turn after a person let it add
// content to one of their pages (artifact_content_request). The follow-up was
// recorded in the permission's own transaction, with the request's ID in place
// of an escalation's. The browser sends nothing itself, so there is no grace
// period; when this never runs, the sweep queues the same row.
func (b *Bridge) ContentAllowed(ctx context.Context, f chatqueue.AskFollowup) {
	if b.queue != nil {
		b.queueFollowup(ctx, f)
	}
}
