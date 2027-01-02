package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/chatentities"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// K3: an approval card says what the agent will do, who it reaches and what
// it would send, instead of the gate's rule text alone.

// maxActionPreview bounds decision.action_preview (runes).
const maxActionPreview = 4000

func actionText(s string, max int) string {
	s = strings.TrimSpace(inbox.RedactSecrets(s))
	if len([]rune(s)) > max {
		return truncate(s, max-1)
	}
	return s
}

// withHeldAction fills the action of a routine's held crewship call from its
// waitpoint prompt. Any other waitpoint keeps its own title only.
func withHeldAction(d *chatentities.DecisionCard, prompt string) {
	held, ok := pipeline.DescribeHeldAction(prompt)
	if !ok {
		return
	}
	d.ActionSummary = actionText(held.Summary, 240)
	d.ActionPreview = actionText(held.Preview, maxActionPreview)
}

// withRunApprovalAction describes a whole-run approval: the agent answers in
// this chat, which everyone in the chat reads.
func (r *Router) withRunApprovalAction(ctx context.Context, d *chatentities.DecisionCard, chatID string) {
	d.ActionSummary = "answer in this chat"
	var people int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
		SELECT created_by AS user_id FROM chats WHERE id=? AND created_by IS NOT NULL
		UNION SELECT user_id FROM chat_participants WHERE chat_id=?)`, chatID, chatID).Scan(&people); err != nil || people < 1 {
		return
	}
	d.Audience = audienceLine(people)
}

func audienceLine(people int) string {
	if people == 1 {
		return "Reply in this chat · 1 person"
	}
	return fmt.Sprintf("Reply in this chat · %d people", people)
}
