package chatbridge

import (
	"context"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
)

// keptPromiseEndedPrefix starts the id of the note that ends a kept promise.
// The server shows it until the message it names is answered.
const keptPromiseEndedPrefix = "credwait-notrun-"

// endKeptPromise handles a saved message that already has its not-run note.
// One kept for a missing model credential was promised an answer ("will be
// answered after that"), so a later refusal for another reason adds a second
// note with that reason: without it the message would end in silence. It is
// written once per message and not at all when the message has an answer.
//
// noted reports that the message already has a note of its own, so the caller
// must not write the first one again.
func (b *Bridge) endKeptPromise(ctx context.Context, chatID, messageID, reason string) (noted bool, err error) {
	if b.convStore == nil || chatID == "" || messageID == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
	defer cancel()
	b.keptPromiseMu.Lock()
	defer b.keptPromiseMu.Unlock()
	msgs, err := b.convStore.ReadTranscript(ctx, chatID)
	if err != nil {
		return false, err
	}
	text, promised := "", false
	for _, m := range msgs {
		switch m.ID {
		case messageID:
			if m.Role == conversation.RoleUser {
				text = m.Content
			}
		case "notrun-" + messageID:
			noted = true
			meta, _ := m.Metadata.(map[string]any)
			promised = meta["waiting_for_credential"] == true
		case keptPromiseEndedPrefix + messageID:
			return true, nil
		default:
			if promised && m.Role == conversation.RoleAssistant {
				return true, nil
			}
		}
	}
	if !promised {
		return noted, nil
	}
	content := keptPromiseEndedText(text, reason)
	if err := b.convStore.Append(ctx, chatID, conversation.Message{
		ID:        keptPromiseEndedPrefix + messageID,
		Role:      conversation.RoleSystem,
		Content:   content,
		Parts:     []conversation.Part{{Type: "error", Content: content}},
		Metadata:  map[string]any{"waiting_for_credential": false, "credential_wait_ended": true, "message_id": messageID},
		Timestamp: time.Now().UTC(),
	}); err != nil {
		return true, err
	}
	if err := b.convStore.SyncSession(ctx, chatID); err != nil {
		return true, err
	}
	if err := b.resolver.IncrementMessageCount(ctx, chatID, 1); err != nil {
		b.logger.Warn("increment message count (kept message not run)", "chat_id", chatID, "error", err)
	}
	return true, nil
}

// keptPromiseEndedText names the message, because several kept in one chat end
// together below all of them.
func keptPromiseEndedText(message, reason string) string {
	body, _ := splitAttachmentBlock(message)
	quote := []rune(strings.Join(strings.Fields(body), " "))
	if len(quote) == 0 {
		return reason
	}
	if len(quote) > 60 {
		quote = append(quote[:59], '…')
	}
	name := "Your message “" + string(quote) + "”"
	if rest, ok := strings.CutPrefix(reason, "Your message "); ok {
		return name + " " + rest
	}
	return name + " was saved but did not run. " + reason
}
