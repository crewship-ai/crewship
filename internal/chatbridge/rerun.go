package chatbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/askforms"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

// rerunPlan is a validated "Answer again" or edit-last request (chat v5, B1).
// Only the last finished turn can be answered again and only the person's
// last message can be edited; older turns are never rewritten.
type rerunPlan struct {
	kind string
	// user is the person's message the new turn answers (answer_again) or
	// replaces (edit_last).
	user conversation.Message
	// supersede lists the messages the new version replaces, oldest first.
	supersede []string
	// revision is the transcript revision the plan was made against.
	revision int64
	runID    string
	// question is what answer_again sends: the saved message without the
	// Page block it was saved with. The Page is resolved again (page).
	question string
	// page is the Page the person's message was sent with. A rerun
	// resolves it again, with the access checks of a new send, so the new
	// answer reads the Page as it is now. A question keeps its version.
	page *pageRequest
}

// messageArtifactRefs is implemented by the artifact reference recorder: it
// reports whether a message holds recorded Sheet or artifact references.
type messageArtifactRefs interface {
	MessageHasArtifactRefs(ctx context.Context, workspaceID, messageID string) (bool, error)
}

// unrepeatableTurn refuses a rerun whose original context cannot be rebuilt.
func unrepeatableTurn(revision int64) *ws.RerunRefusal {
	return rerunRefusal(ws.RerunUnsupportedTurn, "This message's Page or attached artifacts cannot be repeated. Send it again instead.", revision)
}

// savedPageContext reads the page_context a saved message carries.
func savedPageContext(raw any) (PageChatContext, bool) {
	var page PageChatContext
	data, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(data, &page) != nil || page.Slug == "" {
		return PageChatContext{}, false
	}
	return page, true
}

// rerunUnsupportedMetadata names purposes a rerun cannot repeat faithfully:
// they were admitted for the original send only.
var rerunUnsupportedMetadata = []string{
	askforms.EnvelopeMetadataKey,
	documents.CreationMetadataKey,
	documents.ComposerCreationMetadataKey,
	"document_iteration_intent",
	artifacts.ProjectIntentMetadataKey,
}

func rerunRefusal(reason, message string, revision int64) *ws.RerunRefusal {
	return &ws.RerunRefusal{Reason: reason, Message: message, Revision: revision}
}

// planRerun checks a rerun against the live transcript without changing it.
func (b *Bridge) planRerun(ctx context.Context, info *ChatInfo, userID, chatID string, req *ws.RerunRequest) (*rerunPlan, error) {
	if req.Kind != ws.RerunAnswerAgain && req.Kind != ws.RerunEditLast {
		return nil, fmt.Errorf("unknown rerun kind %q", req.Kind)
	}
	if info.Visibility == "group" {
		return nil, rerunRefusal(ws.RerunUnsupportedChat, "Group chats do not keep answer versions.", 0)
	}
	if b.convStore == nil {
		return nil, fmt.Errorf("rerun: no conversation store")
	}
	view, err := b.convStore.ReadTranscriptView(ctx, chatID, false)
	if err != nil {
		return nil, fmt.Errorf("rerun: read transcript: %w", err)
	}
	if req.ExpectedRevision != nil && *req.ExpectedRevision != view.Revision {
		return nil, rerunRefusal(ws.RerunConversationChanged, "This conversation changed. Reload it and try again.", view.Revision)
	}
	notLast := func(message string) error {
		return rerunRefusal(ws.RerunNotLastTurn, message, view.Revision)
	}
	msgs := view.Messages
	lastUser := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == conversation.RoleUser {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		return nil, notLast("There is no message to answer again.")
	}
	user := msgs[lastUser]
	if user.AuthorUserID != "" && user.AuthorUserID != userID {
		return nil, notLast("Only the person who wrote the last message can answer it again or edit it.")
	}
	if user.NativeCraftInstruction {
		return nil, rerunRefusal(ws.RerunUnsupportedTurn, "This message started a task and cannot be repeated.", view.Revision)
	}
	after := msgs[lastUser+1:]
	plan := &rerunPlan{kind: req.Kind, user: user, revision: view.Revision, question: user.Content}
	// The Page the message was sent with goes with the rerun, resolved again;
	// a saved message whose Page block cannot be separated is refused.
	if meta, ok := user.Metadata.(map[string]any); ok {
		if raw, present := meta["page_context"]; present {
			page, ok := savedPageContext(raw)
			block := pageContextBlock(page)
			if !ok || !strings.HasSuffix(user.Content, block) {
				return nil, unrepeatableTurn(view.Revision)
			}
			plan.page = &pageRequest{slug: page.Slug, ask: page.Mode == PageModeAsk, version: page.Version}
			plan.question = strings.TrimSuffix(user.Content, block)
		}
	}
	// Sheet and artifact references are recorded on the message itself: answer
	// again keeps the message, so they stay; an edit is a new message the
	// person's consent was never given for, so it is refused.
	if req.Kind == ws.RerunEditLast && b.artifactRefRecorder != nil {
		if lister, ok := b.artifactRefRecorder.(messageArtifactRefs); ok {
			has, err := lister.MessageHasArtifactRefs(ctx, info.WorkspaceID, user.ID)
			if err != nil {
				return nil, fmt.Errorf("rerun: artifact references: %w", err)
			}
			if has {
				return nil, unrepeatableTurn(view.Revision)
			}
		}
	}
	for _, m := range after {
		plan.supersede = append(plan.supersede, m.ID)
	}

	switch req.Kind {
	case ws.RerunAnswerAgain:
		if meta, ok := user.Metadata.(map[string]any); ok {
			for _, key := range rerunUnsupportedMetadata {
				if _, present := meta[key]; present {
					return nil, rerunRefusal(ws.RerunUnsupportedTurn, "This answer came from a form or document request and cannot be run again. Send the request again instead.", view.Revision)
				}
			}
		}
		if req.TurnID == user.ID {
			// The last message has no answer (it failed or never ran): answering
			// it again is allowed while nothing after it came from a run.
			for _, m := range after {
				if m.RunID != "" || m.Role == conversation.RoleAssistant {
					return nil, notLast("Answer again only works on the last answer.")
				}
			}
		} else {
			if len(after) == 0 {
				return nil, notLast("Answer again only works on the last answer.")
			}
			turn := after[len(after)-1]
			matches := turn.ID == req.TurnID || (turn.RunID != "" && turn.RunID == req.TurnID)
			if !matches || (turn.Role != conversation.RoleAssistant && turn.Role != conversation.RoleSystem) {
				return nil, notLast("Answer again only works on the last answer.")
			}
		}
		if len(plan.supersede) == 0 && req.TurnID != user.ID {
			return nil, notLast("Answer again only works on the last answer.")
		}
	case ws.RerunEditLast:
		if req.TurnID != user.ID {
			return nil, notLast("Only your last message can be edited.")
		}
		plan.supersede = append([]string{user.ID}, plan.supersede...)
	}
	return plan, nil
}

// recheckRerun runs under the chat's run slot. It checks the plan again
// against the transcript as it is now and picks the rerun's run id. It
// changes nothing; commitRerun records the result.
func (b *Bridge) recheckRerun(ctx context.Context, info *ChatInfo, userID, chatID string, req *ws.RerunRequest, plan *rerunPlan) error {
	recheck := *req
	planned := plan.revision
	recheck.ExpectedRevision = &planned
	fresh, err := b.planRerun(ctx, info, userID, chatID, &recheck)
	if err != nil {
		return err
	}
	plan.supersede = fresh.supersede
	plan.runID = generateMsgID()
	return nil
}

// commitRerun marks the older version and admits the rerun. It runs after
// the new turn is saved (an edit's new message; an "answer again" saves
// nothing), so a failed save leaves the transcript as it was.
func (b *Bridge) commitRerun(ctx context.Context, userID, chatID string, req *ws.RerunRequest, plan *rerunPlan, triggerMessageID string) error {
	if len(plan.supersede) > 0 {
		reason := conversation.SupersedeAnswerAgain
		if plan.kind == ws.RerunEditLast {
			reason = conversation.SupersedeEdit
		}
		if _, err := b.convStore.Supersede(ctx, chatID, conversation.SupersedeRecord{
			MessageIDs:  plan.supersede,
			Reason:      reason,
			ByRunID:     plan.runID,
			ByMessageID: triggerMessageID,
			ActorUserID: userID,
		}); err != nil {
			return fmt.Errorf("rerun: record older version: %w", err)
		}
	}
	revision, err := b.convStore.Revision(ctx, chatID)
	if err != nil {
		revision = 0
	}
	req.Admit(ws.RerunAdmission{
		RunID:                plan.runID,
		TriggerMessageID:     triggerMessageID,
		SupersededMessageIDs: append([]string(nil), plan.supersede...),
		Revision:             revision,
	})
	return nil
}

// Chat v5 event types and metadata keys.
const (
	// TurnSupersededEventType announces that an admitted rerun made messages
	// older versions. Metadata: message_ids, reason, by_run_id,
	// trigger_message_id.
	TurnSupersededEventType = "turn_superseded"
	// ContextReportEventType carries what a run's composed context holds.
	ContextReportEventType = "context_report"
	// MessageSavedEventType confirms a stopped reply was saved. Metadata:
	// message_id, interrupted, replied_at, revision.
	MessageSavedEventType = "message_saved"
	// InterruptedMetadataKey marks a reply the person stopped.
	InterruptedMetadataKey = "interrupted"
)

// withMeasuredContext returns the report with the runtime-reported context
// size (measured_tokens, measured_scope), and whether it changed. The map is
// copied so a report already handed to the stream is never mutated.
//
// Within one run (meta is that run's own report) the measured size only
// grows: the conversation does, and a smaller figure comes from a call that
// did not read all of it. The one exception is the runtime compacting the
// conversation (allowDrop, after a compaction event): the next figure stands
// even when it is smaller.
func withMeasuredContext(meta map[string]any, tokens int, scope string, allowDrop bool) (map[string]any, bool) {
	if prev, _ := meta["measured_tokens"].(int); meta["measured_scope"] == scope && (prev == tokens || (prev > tokens && !allowDrop)) {
		return meta, false
	}
	next := make(map[string]any, len(meta)+2)
	for k, v := range meta {
		next[k] = v
	}
	next["measured_tokens"] = tokens
	next["measured_scope"] = scope
	return next, true
}

// contextReportMetadata is the event and history form of a context report.
func contextReportMetadata(r orchestrator.ContextReport) map[string]any {
	return map[string]any{
		"history_messages":      r.HistoryMessages,
		"summarized_messages":   r.SummarizedMessages,
		"dropped_messages":      r.DroppedMessages,
		"summarized":            r.Summarized,
		"summary_available":     r.Summarized && r.SummaryPersistable && r.Summary != "",
		"history_tokens":        r.HistoryTokens,
		"history_budget_tokens": r.HistoryBudgetTokens,
		"prompt_tokens":         r.PromptTokens,
		"window_tokens":         r.WindowTokens,
		"model":                 r.Model,
	}
}
