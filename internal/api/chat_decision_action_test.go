package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// K3: a held crewship call's card names the action and shows its payload,
// redacted; it never falls back to the person's message.
func TestChatDecisionHeldActionCarriesActionSummaryAndRedactedPreview(t *testing.T) {
	args := map[string]any{"identifier": "CRE-12", "body": "Weekly scan done. deploy used AKIAIOSFODNN7EXAMPLE for s3"}
	raw, _ := json.Marshal(args)
	binding := pipeline.CrewshipApprovalBinding("op", "issue.comment", args)
	// The prompt exactly as the routine runner writes it (runner_crewship.go).
	prompt := fmt.Sprintf("The crew's autonomy level (%s) requires approval for %s. Step %q will run %s with these arguments once approved:\n\n%s",
		"supervised", "issue_write", "notify", "issue.comment", "```json\n"+string(raw)+"\n```")
	d := newWaitpointCardRigAt(t, nil, prompt, pipeline.CrewshipApprovalStepKey("notify", binding))
	card := d.read(t).Decision
	if card.ActionSummary != "comment on CRE-12" {
		t.Fatalf("action_summary = %q", card.ActionSummary)
	}
	if !strings.HasPrefix(card.ActionPreview, "Weekly scan done.") || strings.Contains(card.ActionPreview, "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("action_preview = %q (want the comment body, redacted)", card.ActionPreview)
	}
	if card.Audience != "" {
		t.Fatalf("a routine call states no audience it cannot prove: %q", card.Audience)
	}
	if err := validateDecisionCard(*card); err != nil {
		t.Fatalf("card with action fields fails validation: %v", err)
	}
}

func TestChatDecisionPlainWaitpointHasNoActionFields(t *testing.T) {
	d := newWaitpointCardRigWithPrompt(t, nil, "Approve the weekly post to #lending")
	card := d.read(t).Decision
	if card.ActionSummary != "" || card.ActionPreview != "" || card.Audience != "" {
		t.Fatalf("plain approval got action fields: %+v", card)
	}
}

// A whole-run approval answers in the chat: the audience counts its people.
func TestChatDecisionRunApprovalCarriesAudience(t *testing.T) {
	d := newApprovalDecisionRig(t)
	card := d.read(t).Ref.Decision
	if card.ActionSummary != "answer in this chat" || card.ActionPreview != "" {
		t.Fatalf("run approval action = %q, preview %q", card.ActionSummary, card.ActionPreview)
	}
	var people int
	if err := d.f.h.db.QueryRow(`SELECT COUNT(*) FROM (SELECT created_by AS user_id FROM chats WHERE id=? AND created_by IS NOT NULL UNION SELECT user_id FROM chat_participants WHERE chat_id=?)`, d.f.chat, d.f.chat).Scan(&people); err != nil {
		t.Fatal(err)
	}
	if people < 1 || card.Audience != audienceLine(people) {
		t.Fatalf("audience = %q for %d people", card.Audience, people)
	}
	execOrFatal(t, d.f.h.db, `INSERT INTO users (id, email, full_name) VALUES ('second-person', 'second@example.test', 'Second')`)
	execOrFatal(t, d.f.h.db, `INSERT INTO chat_participants (chat_id, user_id, role) VALUES (?, 'second-person', 'member')`, d.f.chat)
	if card := d.read(t).Ref.Decision; card.Audience != audienceLine(people+1) {
		t.Fatalf("audience after a second person joined = %q", card.Audience)
	}
	if audienceLine(1) != "Reply in this chat · 1 person" || audienceLine(3) != "Reply in this chat · 3 people" {
		t.Fatal("audience wording")
	}
}
