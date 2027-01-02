package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/crewship-ai/crewship/internal/ws"

	"github.com/crewship-ai/crewship/internal/conversation"
)

// ResendOfMetadataKey names, in a send's metadata, the saved not-run message that "Send again"
// replays. The content of the send is ignored; the saved message runs.
const ResendOfMetadataKey = "resend_of"

// ErrResendUnavailable refuses "Send again": the message is not this person's, was never saved
// as not run, or already has an answer.
var ErrResendUnavailable = errors.New("message cannot be sent again")

// errResendNoteMissing is ErrResendUnavailable for a saved, unanswered
// message whose not-run note is not written yet. A credential wait is
// recorded just before that note (keepWaitingForCredential), so a sweep in
// between must keep the wait for a later sweep instead of ending it.
var errResendNoteMissing = fmt.Errorf("%w: not-run note not written yet", ErrResendUnavailable)

// errResendUndecided is a resend whose message could not be checked for an
// answer. A kept message is tried again on a later sweep.
var errResendUndecided = errors.New("cannot tell whether the message was answered")

// notRunSessionBusyCode is the not_run_reason of a message refused because
// the chat's previous turn still holds its session (ErrChatSessionBusy).
const notRunSessionBusyCode = "chat_session_busy"

// ErrBuildQueueFull means no build job was created for this crew.
var ErrBuildQueueFull = errors.New("The workspace build queue is full. Try again later.")

// ErrEnvironmentMissing marks an enqueue refused because the crew's selected
// environment image is not on this host. Only an explicit rebuild helps.
var ErrEnvironmentMissing = errors.New("the crew's environment is missing")

// environmentMissingReason is the crew_provisioning metadata reason clients
// match to offer the rebuild.
const environmentMissingReason = "environment_missing"

const (
	notRunAgentBusyReason      = "Your message was saved but did not run: the agent is busy with another run. Send it again once the agent is free."
	notRunSessionBusyReason    = "Your message was saved but did not run: the agent is still finishing or recovering a previous turn in this chat. Send it again shortly."
	notRunServerCapacityReason = "Your message was saved but did not run: the server has no free place to run agents right now (its run limit is reached). Send it again in a moment."
	notRunCrewCapacityReason   = "Your message was saved but did not run: this crew already runs as many agents as it can at once. Send it again when one of them finishes, or ask an admin to raise the crew's memory or agent limit."
	notRunBusyChatReason       = "Your message was saved but did not run: the agent was still answering in this chat. Send it again once it has finished."
	notRunPendingReviewReason  = "Your message was saved but did not run: the agent's hire is awaiting operator approval. Send it again once it is approved."
	notRunRuntimeReason        = "Your message was saved but did not run: the agent's environment could not start. Send it again."
	notRunRestartReason        = "Your message was saved but did not run: the server was restarting. Send it again."
	notRunUnavailableReason    = "Your message was saved but did not run. Send it again if it is still needed."
	notRunStartedBeforeReason  = "Your message was already started before the server restarted, so it was not started again. Check what the agent did, then send it again if it is still needed."
	notRunProvisionReason      = "Your message was saved but did not run: the agent's environment could not be built. Send it again once that is fixed."
	notRunEnvironmentMissing   = "Your message was saved but did not run: this crew's environment is missing from the server. A workspace owner, admin or manager can rebuild it. Then send your message again."
)

// A queued item cannot carry version-bound artifact references. Explain why
// a send with a document needs attention even after the agent becomes free.
func busyMessageReason(reason string, hasRefs bool) string {
	if hasRefs {
		return "The agent is busy. Your message was saved but did not run. Messages with document access cannot queue automatically. When the agent is free, check the open document and send your request again."
	}
	return reason
}

// resendNotRun finds the message a "Send again" names. Only the author's own message in a
// private chat that was recorded as not run and has no later agent answer qualifies.
func (b *Bridge) resendNotRun(ctx context.Context, info *ChatInfo, userID, chatID string, metadata map[string]any) (conversation.Message, bool, any, error) {
	raw, present := metadata[ResendOfMetadataKey]
	if !present {
		return conversation.Message{}, false, nil, nil
	}
	id, _ := raw.(string)
	if id == "" || b.convStore == nil || info.Visibility == "group" {
		return conversation.Message{}, false, nil, ErrResendUnavailable
	}
	msgs, err := b.convStore.ReadTranscript(ctx, chatID)
	if err != nil {
		return conversation.Message{}, false, nil, ErrResendUnavailable
	}
	at := -1
	for i, m := range msgs {
		if m.ID == id && m.Role == conversation.RoleUser && m.AuthorUserID == userID {
			at = i
			break
		}
	}
	if at < 0 {
		return conversation.Message{}, false, nil, ErrResendUnavailable
	}
	var note *conversation.Message
	answered := false
	for _, m := range msgs[at+1:] {
		answered = answered || m.Role == conversation.RoleAssistant
		if m.ID == "notrun-"+id {
			note = &m
		}
	}
	if answered && note != nil && promisesAnswer(*note) {
		// Several messages can wait for the same account, so an answer here may
		// belong to another one. Only an answer to this message ends its promise.
		own, unsure, err := b.answeredMessage(ctx, chatID, id, msgs[at+1:])
		if err != nil {
			return conversation.Message{}, false, nil, fmt.Errorf("%w: %w", errResendUndecided, err)
		}
		answered = own || unsure
	}
	if answered {
		return conversation.Message{}, false, nil, ErrResendUnavailable
	}
	if note == nil {
		return conversation.Message{}, false, nil, errResendNoteMissing
	}
	noteMeta, _ := note.Metadata.(map[string]any)
	if noteMeta["reason"] == ws.SheetConsentStaleReason {
		originalRefs := noteMeta[ArtifactRefsMetadataKey]
		original, _, err := requestedArtifactRefs(noteMeta)
		pages, present, retryErr := requestedArtifactRefs(metadata)
		oldVersion, newVersion := requestedArtifactRefVersions(noteMeta), requestedArtifactRefVersions(metadata)
		if err != nil || retryErr != nil || !present || !slices.Equal(original, pages) {
			return msgs[at], true, originalRefs, ErrArtifactConsentStale
		}
		for _, page := range pages {
			if newVersion[page] <= oldVersion[page] {
				return msgs[at], true, originalRefs, ErrArtifactConsentStale
			}
		}
		return msgs[at], true, originalRefs, nil
	}
	return msgs[at], true, nil, nil
}

// NotRunCapacityReason is the sentence kept with a message that a full server or
// crew refused (ws.ErrServerCapacity).
func NotRunCapacityReason(err error) string {
	if errors.Is(err, ws.ErrCrewCapacity) {
		return notRunCrewCapacityReason
	}
	return notRunServerCapacityReason
}
