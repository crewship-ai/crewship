package notifyroute

import (
	"context"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/notify"
)

// A notification leaves for a mailbox or a channel that the app does not
// control. By default it is a prompt: a fixed sentence for its kind and a link,
// with nothing its producer wrote. Text goes out only for the few sources below
// that prove who may read it.

type textClearance int

const (
	sendNothing textClearance = iota
	sendPrompt
	sendText
)

// clearText decides about every item that is neither a private work failure nor
// a journal entry. A chat that is named has to be readable before anything else
// is asked.
func (r *Router) clearText(ctx context.Context, item inbox.Item, uid string, trusted bool) (textClearance, error) {
	named, hasChat := item.Payload["chat_id"]
	chat, _ := named.(string)
	if item.Kind == inbox.KindEscalation {
		return r.clearEscalation(ctx, item, chat, uid)
	}
	reply := item.Kind == inbox.KindMessage && strings.HasPrefix(item.SourceID, "chat_reply_")
	if hasChat || reply {
		readable, err := chataudience.CanReadInWorkspace(ctx, r.db, chat, uid, item.WorkspaceID)
		switch {
		case err != nil:
			return sendNothing, err
		case readable && reply && item.SourceID == "chat_reply_"+chat+"_"+uid:
			return sendText, nil
		case reply || !readable:
			return sendNothing, nil
		}
		return sendPrompt, nil
	}
	run := textRun(item)
	if run == "" || item.Kind == inbox.KindRunNeedsHuman && !trusted {
		return sendPrompt, nil
	}
	shared, err := chataudience.RoutineRunIsShared(ctx, r.db, item.WorkspaceID, run)
	if err != nil {
		return sendNothing, err
	}
	if shared {
		return sendText, nil
	}
	return sendPrompt, nil
}

// clearEscalation never sends the question. A person who may not read the chat
// its source run proves is not told about it, and neither is anybody when the
// notification names another chat than the question.
func (r *Router) clearEscalation(ctx context.Context, item inbox.Item, chat, uid string) (textClearance, error) {
	ok, err := chataudience.CanReadVerifiedEscalation(ctx, r.db, item.WorkspaceID, item.SourceID, uid)
	if err != nil || !ok {
		return sendNothing, err
	}
	var other bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM escalations e WHERE e.workspace_id=? AND e.id=? AND ?<>'' AND COALESCE(e.chat_id,'')<>?)`,
		item.WorkspaceID, item.SourceID, chat, chat).Scan(&other); err != nil || other {
		return sendNothing, err
	}
	return sendPrompt, nil
}

// textRun is the routine run whose values an item repeats, for the kinds that
// may carry them. A card for one person is not one of them: it asks about text
// of a chat, and who may decide it can change.
func textRun(item inbox.Item) string {
	key := ""
	switch {
	case item.Kind == inbox.KindRunNeedsHuman:
		// Several runs may share a card. Its context names the one that spoke last.
		about, _ := item.Payload["context"].(map[string]any)
		run, _ := about["run"].(string)
		return run
	case item.Kind == inbox.KindFailedRun:
		key = "run_id"
	case item.Kind == inbox.KindMessage && item.Payload["subkind"] == "routine_update",
		item.Kind == inbox.KindWaitpoint && item.TargetUserID == "":
		key = "pipeline_run_id"
	}
	run, _ := item.Payload[key].(string)
	return run
}

var kindPrompts = map[string]string{
	inbox.KindWaitpoint:                     "An approval is waiting for you",
	inbox.KindEscalation:                    "Something needs your review",
	inbox.KindRunNeedsHuman:                 "A run needs your input",
	inbox.KindFailedRun:                     "A routine run failed",
	inbox.KindMemoryConsolidation:           "There is an update about agent memory",
	inbox.KindScheduleMissed:                "A schedule missed its time",
	inbox.KindScheduleCircuitBreakerTripped: "A schedule was paused after repeated failures",
	inbox.KindWebhookFireFailed:             "A webhook keeps failing to start its routine",
	inbox.KindAutomationEnqueueFailed:       "An automation could not start its routine",
}

// sourcePrompts say more than the kind does, by the start of the source ID.
var sourcePrompts = []struct{ prefix, title string }{
	{"audit_chain:", "The audit journal needs attention"},
	{"audit_verified:", "The audit journal was verified"},
	{"backup_incident:", "Backup needs attention"},
	{"client-answers:", "A client sent answers"},
	{"client-message:", "A client sent a message"},
	{"conversation_", "There is new activity in a conversation"},
	{"document-result:", "Your requested document is ready"},
	{"issue_review_", "An issue is ready for review"},
	{"keeperhealth_", "The Keeper needs attention"},
	{"mention_", "There is an update about a mention"},
	{"page-", "A page needs attention"},
	{"provider-login-relogin:", "A provider login needs to be renewed"},
}

// withheldKey marks an item that was reduced to its prompt.
const withheldKey = "text_withheld"

// promptOnly is an item without anything its producer wrote.
func promptOnly(item inbox.Item) inbox.Item {
	title := kindPrompts[item.Kind]
	if title == "" {
		title = "You have a new notification"
	}
	for _, p := range sourcePrompts {
		if strings.HasPrefix(item.SourceID, p.prefix) {
			title = p.title
		}
	}
	if item.Payload["subkind"] == inbox.DigestSubkind {
		title = fmt.Sprintf("%d routine runs completed quietly", count(item.Payload["succeeded"])+count(item.Payload["no_change"]))
	}
	item.Title, item.BodyMD = title, "Open Crewship to read it."
	item.Payload = map[string]any{withheldKey: true}
	return item
}

// promptMessage is what leaves for a prompt, written field by field: whatever
// is not set here does not go out. The source ID names chats, clients, pages and
// people, so it stays in the outbox.
func promptMessage(category string, item inbox.Item) notify.CategoryMessage {
	msg := notify.CategoryMessage{
		WorkspaceID: item.WorkspaceID, Category: category,
		Title: item.Title, Body: item.BodyMD,
		Priority: "low", SourceKind: "notification",
	}
	if notify.PriorityRank(item.Priority) > 0 {
		msg.Priority = item.Priority
	}
	if _, known := kindPrompts[item.Kind]; known || item.Kind == inbox.KindMessage {
		msg.SourceKind = item.Kind
	}
	msg.Links, _ = notificationFacts(item.Kind, nil)
	if len(msg.Links) == 0 {
		msg.Links = []notify.Link{{Label: "Open inbox", Path: "/inbox"}}
	}
	return msg
}

// count reads a number as its producer wrote it or as it comes back from JSON.
func count(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return 0
}
