package chatbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Chat v5 backend: the per-chat message queue (B4), the deferred run after a
// missing model credential is added (B9), and the attachment lookup that
// feeds native file arguments (B8). Shapes are documented for the client in
// components/features/chat/v5/BACKEND-API-2.md.
//
// Queue rules (owner decisions, 2. 12. 2026):
//   - a send with queue_if_busy during a live run is queued, not refused;
//   - when the run ends successfully the next queued message starts
//     automatically, as its own author, through HandleChatMessage. It
//     starts from the agent's mailbox (agent_mailbox.go), in the order
//     messages were accepted across all chats of the agent: a chat whose
//     message waited longer for the agent goes first;
//   - a Stop or a failed run pauses the queue: queued messages stay, nothing
//     starts, the client offers "Send now" and Remove;
//   - after a restart every queued message is paused, except a chat whose
//     queue waited only for its agent (serial mailbox, agent_mailbox.go):
//     the agent worked elsewhere, or the chat's own run had ended
//     successfully and its next message had not started yet. It stays
//     queued and starts once the agent is free;
//   - a message waiting for a model credential holds the items queued
//     behind it in its chat (they stay queued, not paused);
//   - a message that waits for a model credential (B9) runs once when a
//     credential that pays for the agent's model appears.

// QueueRunHost is what the bridge needs from the WebSocket hub to run a turn
// the server started on a person's behalf. *ws.Hub satisfies it.
type QueueRunHost interface {
	BeginSessionRun(chatID string) ws.SessionRun
	RegisterServerRun(userID, chatID string, cancel context.CancelFunc) (release func(err error), ok bool)
	ServerRunContext() context.Context
	BroadcastChannel(prefix, id, eventType string, payload any)
}

// chatTurn is what HandleChatMessage learns about one call of its body.
type chatTurn struct {
	// claimed: this turn owned the chat's run slot (and the agent's), so
	// its outcome decides what the queue does next.
	claimed bool
	// mailboxAgent: the send was queued because this agent was busy
	// elsewhere (serial mailbox).
	mailboxAgent string
	// agentID: the agent whose run lock the claimed turn held.
	agentID string
	// slotAgent: the chat's agent, once this turn held the chat's run slot.
	slotAgent string
	// stopAsked: a person stopped this server-started turn.
	stopAsked bool
	// itemStarted, for a claimed item: it has its turn now.
	itemStarted func()
}

// Not-run code and note texts for B9. The "will be answered" sentence is
// used only when the wait was recorded, so the automatic run really exists.
const (
	notRunCredentialCode        = "model_credential_missing"
	credentialWaitAnsweredText  = "This agent can't run yet: no model credential it can use is set up for it. Your message is kept and will be answered after one is added and assigned to this agent."
	credentialWaitResendText    = "This agent can't run yet: no model credential it can use is set up for it. Your message is kept. Send it again after the credential is added and assigned to this agent."
	credentialWaitSweepInterval = 30 * time.Second
	credentialWaitExpiredText   = "This message was not answered: no model credential for this agent appeared within 7 days. Send it again after the credential is added and assigned to this agent."
)

// A server run waits this long in total for the author's own socket run of
// the chat to release its cancel registration. Vars so tests can shorten it.
var (
	serverRunRegisterAttempts = 40
	serverRunRegisterBackoff  = 50 * time.Millisecond
)

// chatQueueHeld reports whether queued chat work must not start on its own:
// the queue hold an instance restore leaves (or a quiet window) is on. A
// var so tests can set it.
var chatQueueHeld = quiesce.QueuePaused

// credentialWaitMaxAge is how long a kept message waits for a credential
// before the promise to answer it ends. A var so tests can shorten it.
var credentialWaitMaxAge = 7 * 24 * time.Hour

// SetChatQueue enables the queue and credential waits. host may be nil in
// tests; server runs then stream nowhere and cannot be stopped by a socket.
func (b *Bridge) SetChatQueue(store *chatqueue.Store, host QueueRunHost) {
	b.queue = store
	b.queueHost = host
}

// SetAttachmentLookup enables native attachment arguments (B8).
func (b *Bridge) SetAttachmentLookup(l *chatqueue.AttachmentLookup) {
	b.attachmentLookup = l
}

// StagedUploadDeliverer writes a crew's staged chat attachments into its
// running container (internal/stagedupload).
type StagedUploadDeliverer interface {
	Deliver(ctx context.Context, crewID, containerID string) (int, error)
}

// SetStagedUploadDeliverer enables delivery of attachments uploaded while the
// crew container was down (V15/B8: a file on a fresh chat's first message).
func (b *Bridge) SetStagedUploadDeliverer(d StagedUploadDeliverer) {
	b.stagedUploads = d
}

// deliverStagedUploads runs once the crew container is up and before the turn
// is built, so the adapter and native blocks find the files at their paths.
// A failure is logged; the turn still runs and the file stays staged.
func (b *Bridge) deliverStagedUploads(ctx context.Context, crewID, containerID string) {
	if b.stagedUploads == nil || containerID == "" {
		return
	}
	n, err := b.stagedUploads.Deliver(ctx, crewID, containerID)
	if n > 0 {
		b.logger.Info("delivered staged chat attachments", "crew_id", crewID, "count", n)
	}
	if err != nil {
		b.logger.Warn("staged chat attachments not delivered", "crew_id", crewID, "error", err)
	}
}

// RecoverQueueAfterRestart pauses ordinary messages and recovers claimed
// waits; mailbox items stay queued for the sweeper's first mailbox wake.
// Call once at boot, before the server accepts sends.
func (b *Bridge) RecoverQueueAfterRestart(ctx context.Context) error {
	if b.queue == nil {
		return nil
	}
	// Reconcile the durable transcript before releasing an unacknowledged
	// direct send. A crash may have happened on either side of the append.
	prepared, recoveryErr := b.queue.PreparedDirectSends(ctx)
	for _, send := range prepared {
		recoveryErr = errors.Join(recoveryErr, b.reconcilePreparedDirectSend(ctx, send))
	}
	items, err := b.queue.StartingHumanItems(ctx)
	recoveryErr = errors.Join(recoveryErr, err)
	var checked []string
	for _, item := range items {
		if err := b.reconcileQueuedAppend(ctx, item); err != nil {
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("reconcile queued transcript %s in chat %s: %w", item.ID, item.ChatID, err))
			continue
		}
		checked = append(checked, item.ID)
	}
	return errors.Join(recoveryErr, b.queue.ReleasePendingSends(ctx), b.queue.ResetAfterTranscriptCheck(ctx, checked))
}

func queuedMessageID(itemID string) string { return "msg_queued_" + itemID }

// Called before resetting interrupted claims. The append and dequeue live in
// different stores, so verify the stable transcript ID before allowing replay.
func (b *Bridge) reconcileQueuedAppend(ctx context.Context, item chatqueue.Item) error {
	if b.convStore == nil {
		return errors.New("conversation store unavailable")
	}
	id := queuedMessageID(item.ID)
	messages, err := b.convStore.ReadTranscriptForRecovery(ctx, item.ChatID)
	if err != nil {
		return err
	}
	var saved, reported bool
	for _, m := range messages {
		saved = saved || (m.Role == conversation.RoleUser && m.ID == id && m.AuthorUserID == item.UserID)
		reported = reported || m.ID == "notrun-"+id
	}
	if !saved {
		return nil
	}
	if !reported {
		if err := b.recordNotRun(ctx, item.ChatID, id, "The message was saved, but execution was interrupted before it could start.", nil); err != nil {
			return err
		}
	}
	if err := b.convStore.SyncSession(ctx, item.ChatID); err != nil {
		return err
	}
	return b.queue.DeleteSaved(ctx, item.ChatID, item.ID, id)
}

// ErrHumanAuthorityRefused: the authority a queued, waiting or follow-up turn
// was sent with no longer holds (session or token revoked, member removed or
// changed, chat audience changed). The turn must not run.
var ErrHumanAuthorityRefused = errors.New("the sender's authority no longer holds")

// authorityRefusal reports whether a resolve failure is the host refusing a
// fenced receipt (404/403), as opposed to the host being unreachable.
func authorityRefusal(err error) bool {
	var status *ResolveStatusError
	return errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusForbidden)
}

// resolverUnreachable reports whether a resolve failed because the host's
// HTTP server could not be reached (connection refused while it is not
// listening yet after a restart, a timeout), as opposed to the host
// answering. http.Client reports every transport failure as *url.Error; a
// non-200 answer is a ResolveStatusError instead.
func resolverUnreachable(err error) bool {
	var status *ResolveStatusError
	if errors.As(err, &status) {
		return false
	}
	var transport *url.Error
	return errors.As(err, &transport)
}

// encodeAuthority stores a receipt with a row; "" when there is none.
func encodeAuthority(r *chataudience.Receipt) string {
	if r == nil {
		return ""
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return string(raw)
}

// decodeAuthority reads a stored receipt; nil when absent or unreadable.
func decodeAuthority(s string) *chataudience.Receipt {
	if s == "" {
		return nil
	}
	var r chataudience.Receipt
	if json.Unmarshal([]byte(s), &r) != nil || r.UserID == "" || r.ChatID == "" {
		return nil
	}
	return &r
}

// currentAuthority resolves the sender's receipt now, from the original
// credential the request or socket was authenticated with. nil on failure.
func (b *Bridge) currentAuthority(ctx context.Context, userID, chatID string, credential *auth.OriginalCredential) *chataudience.Receipt {
	resolver, ok := b.resolver.(HumanChatResolver)
	if !ok || userID == "" {
		return nil
	}
	if credential != nil && credential.Valid() && credential.UserID == userID {
		ctx = auth.WithOriginalCredential(ctx, *credential)
	}
	info, err := resolver.ResolveHumanChat(ctx, userID, chatID)
	if err != nil || info == nil {
		return nil
	}
	return info.HumanAuthority
}

// queueRefusal is a queue error the sender may read.
type queueRefusal struct{ text string }

func (e *queueRefusal) Error() string        { return e.text }
func (e *queueRefusal) QueueRefusal() string { return e.text }

// queueable reports whether a send can wait in the queue. Anything that
// carries client metadata (ask-form submissions, Page context, document and
// artifact intents, Sheet references, "Send again") is checked against live
// state when it runs and keeps today's refusal instead.
func queueable(opt ws.ChatMessageOption, resend bool) bool {
	return !resend && !opt.HumanResume && opt.QueuedItemID == "" && opt.Rerun == nil && !hasMetadataBeyondOpenDocument(opt.Metadata)
}

// hasMetadataBeyondOpenDocument reports send metadata other than the
// open_document hint. That hint alone keeps a send queueable; a queued item
// keeps no metadata, so the message then runs without it. A Craft document
// open in such a send is recorded at once as "sent with Allow agent edits
// off" (recordQueuedConsentOff), so a consent given earlier stops carrying.
func hasMetadataBeyondOpenDocument(metadata map[string]any) bool {
	_, open := metadata[OpenDocumentMetadataKey]
	if open {
		return len(metadata) > 1
	}
	return len(metadata) > 0
}

// EnqueueIfBusy implements ws.ChatQueuer for send_message.queue_if_busy.
func (b *Bridge) EnqueueIfBusy(ctx context.Context, userID, chatID, content string, opt ws.ChatMessageOption) (*ws.MessageQueued, error) {
	if b.queue == nil || !b.runInFlight(chatID) || !queueable(opt, false) {
		return nil, nil
	}
	resolver, ok := b.resolver.(HumanChatResolver)
	if !ok || userID == "" {
		return nil, errors.New("authenticated human resolver required")
	}
	if opt.OriginalCredential.Valid() && opt.OriginalCredential.UserID == userID {
		ctx = auth.WithOriginalCredential(ctx, opt.OriginalCredential)
	}
	info, err := resolver.ResolveHumanChat(ctx, userID, chatID)
	if err != nil {
		return nil, fmt.Errorf("resolve chat: %w", err)
	}
	// In a group chat a line that does not mention the agent never runs;
	// it takes the ordinary path and is saved straight away.
	if !ShouldAgentRespond(info.Visibility, content, info.AgentSlug) {
		return nil, nil
	}
	// The run resumes fenced on the sender's authority as of now.
	opt.HumanAuthority = info.HumanAuthority
	queued, err := b.enqueueMessage(ctx, userID, chatID, info.AgentID, content, opt, false)
	if err != nil {
		return nil, err
	}
	if queued != nil {
		b.recordQueuedConsentOff(ctx, info, userID, chatID, queued.ItemID, opt.Metadata)
	}
	return queued, nil
}

// enqueueMessage stores the message of a chat of agentID and announces the
// new queue. If the run it waited for ended in the meantime, the queue
// continues at once, through the agent's mailbox.
//
// A send with a client_message_id is accepted at most once per chat and
// sender (send_dedupe.go): the queue insert turns its reservation into the
// durable acceptance in one transaction. A send that repeats an accepted id
// gets *ws.MessageAlreadyAccepted as its error: nothing is added, announced
// or started.
func (b *Bridge) enqueueMessage(ctx context.Context, userID, chatID, agentID, content string, opt ws.ChatMessageOption, mailboxWait bool) (*ws.MessageQueued, error) {
	if b.queue == nil {
		return nil, errors.New("chat queue unavailable")
	}
	_, files := splitAttachmentBlock(content)
	attachments := make([]chatqueue.Attachment, 0, len(files))
	for _, f := range files {
		attachments = append(attachments, chatqueue.Attachment{Name: path.Base(f), Path: f})
	}
	var mailboxAgentID string
	if mailboxWait {
		mailboxAgentID = agentID
	}
	item, existed, err := b.queue.EnqueueItem(ctx, chatqueue.NewItem{
		MailboxAgentID:  mailboxAgentID,
		ChatID:          chatID,
		UserID:          userID,
		Content:         content,
		Attachments:     attachments,
		MaxTurns:        opt.MaxTurns,
		Authority:       encodeAuthority(opt.HumanAuthority),
		ClientMessageID: opt.ClientMessageID,
		Reservation:     opt.SendReservation,
	})
	if errors.Is(err, chatqueue.ErrQueueFull) {
		return nil, &queueRefusal{"The queue for this chat is full. Wait for the agent to answer, or remove a queued message."}
	}
	if errors.Is(err, chatqueue.ErrInvalid) {
		return nil, &queueRefusal{"This message cannot be queued."}
	}
	var accepted *chatqueue.AlreadyAcceptedError
	if errors.As(err, &accepted) {
		if accepted.Acceptance.State != chatqueue.AcceptanceAccepted {
			return nil, ws.ErrSendInProgress
		}
		return nil, alreadyAccepted(accepted.Acceptance)
	}
	if err != nil {
		return nil, err
	}
	if existed {
		return nil, &ws.MessageAlreadyAccepted{ClientMessageID: opt.ClientMessageID, QueuedItemID: item.ID, Position: item.Position, Status: ws.AcceptedStatusQueued}
	}
	if mailboxWait {
		b.mailbox.setPending(agentID, true)
	}
	if opt.SendReservation != "" {
		b.settleSendWait(opt.SendReservation)
	}
	b.broadcastQueue(chatID)
	if !b.runInFlightOrDrainOwed(chatID) {
		// The run finished between the busy check and the insert, so no
		// completion will drain this item.
		go b.drainQueueFor(chatID, agentID)
	}
	return &ws.MessageQueued{ItemID: item.ID, Position: item.Position}, nil
}

// dequeueSaved removes a queued item once the send that ran it saved it as
// a transcript message.
var errQueuedAppendUnsettled = errors.New("saved queued message awaits reconciliation")

func (b *Bridge) dequeueSaved(chatID, itemID, messageID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	// The item's acceptance (safe retry) names the saved message from now on.
	if err := b.queue.DeleteSaved(ctx, chatID, itemID, messageID); err != nil {
		return errors.Join(errQueuedAppendUnsettled, err)
	}
	b.broadcastQueue(chatID)
	return nil
}

// QueueState is the queue of one chat as clients see it.
type QueueState struct {
	ChatID string           `json:"chat_id"`
	Items  []chatqueue.Item `json:"items"`
	// Paused is true when at least one item waits for "Send now".
	Paused bool `json:"paused"`
	// CredentialWaits are this chat's saved messages that run automatically
	// once a model credential is added (B9).
	CredentialWaits []chatqueue.Wait `json:"credential_waits"`
	// PlaceWaits are this chat's saved messages that run automatically once
	// their crew or the server has a free run place.
	PlaceWaits []chatqueue.Wait `json:"place_waits,omitempty"`
	// HeldReason says why queued items do not start although nothing runs
	// in the chat: "model_credential_missing" while a message of the chat
	// waits for a model credential (the items run after it);
	// "crew_capacity" or "server_capacity" while the agent is free but its
	// crew or the server has no run place. Empty otherwise.
	HeldReason string `json:"held_reason,omitempty"`
}

// ChatQueue returns the queue of a chat. Callers check chat access first.
func (b *Bridge) ChatQueue(ctx context.Context, chatID string) (QueueState, error) {
	state := QueueState{ChatID: chatID, Items: []chatqueue.Item{}, CredentialWaits: []chatqueue.Wait{}}
	if b.queue == nil {
		return state, nil
	}
	items, err := b.queue.List(ctx, chatID)
	if err != nil {
		return state, err
	}
	waits, err := b.queue.ChatWaits(ctx, chatID)
	if err != nil {
		return state, err
	}
	state.Items = items
	for _, w := range waits {
		if w.Reason == chatqueue.WaitPlace {
			state.PlaceWaits = append(state.PlaceWaits, w)
		} else {
			state.CredentialWaits = append(state.CredentialWaits, w)
		}
	}
	queued := false
	for _, it := range items {
		switch it.State {
		case chatqueue.StatePaused:
			state.Paused = true
		case chatqueue.StateQueued:
			queued = true
		}
	}
	if queued && len(state.CredentialWaits) > 0 {
		state.HeldReason = notRunCredentialCode
	} else if queued {
		state.HeldReason = b.capacityWait(chatID)
	}
	return state, nil
}

// broadcastQueue announces the chat's current queue on its session channel.
func (b *Bridge) broadcastQueue(chatID string) {
	if b.queue == nil || b.queueHost == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	state, err := b.ChatQueue(ctx, chatID)
	if err != nil {
		b.logger.Warn("cannot announce chat queue", "chat_id", chatID, "error", err)
		return
	}
	b.queueHost.BroadcastChannel("session", chatID, ws.QueueUpdatedEventType, state)
}

// ChatQueueSnapshot implements ws.ChatQueueController (queue_list).
func (b *Bridge) ChatQueueSnapshot(ctx context.Context, chatID string) (any, error) {
	return b.ChatQueue(ctx, chatID)
}

// queueActionError gives a queue verb's failure a stable code for clients.
type queueActionError struct {
	code string
	err  error
}

func (e *queueActionError) Error() string           { return e.err.Error() }
func (e *queueActionError) Unwrap() error           { return e.err }
func (e *queueActionError) QueueActionCode() string { return e.code }

func asQueueActionError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, chatqueue.ErrNotFound):
		return &queueActionError{"not_found", err}
	case errors.Is(err, chatqueue.ErrNotAuthor):
		return &queueActionError{"not_author", err}
	default:
		return &queueActionError{"unavailable", err}
	}
}

// RemoveQueued deletes a queued message on behalf of its author. itemID may
// also name a saved message that waits for a place or a model credential: it
// stays in the chat and no longer starts by itself.
func (b *Bridge) RemoveQueued(ctx context.Context, chatID, itemID, userID string) error {
	if b.queue == nil {
		return asQueueActionError(chatqueue.ErrNotFound)
	}
	err := b.queue.Remove(ctx, chatID, itemID, userID)
	if errors.Is(err, chatqueue.ErrNotFound) {
		if err = b.queue.WithdrawWait(ctx, chatID, itemID, userID); err == nil {
			b.noteWithdrawn(ctx, chatID, itemID)
			b.broadcastQueue(chatID)
			b.drainUnlessBusy(chatID) // what waited behind it
			b.pokePlaceWaits()
			return nil
		}
	}
	if err != nil {
		return asQueueActionError(err)
	}
	b.broadcastQueue(chatID)
	return nil
}

// SendQueuedNow moves an author's queued (or paused) message to the front
// in state queued. When the chat is idle it starts at once and started is
// true; otherwise it runs right after the current run.
func (b *Bridge) SendQueuedNow(ctx context.Context, chatID, itemID, userID string) (started bool, err error) {
	if b.queue == nil {
		return false, asQueueActionError(chatqueue.ErrNotFound)
	}
	// "Send now" is a fresh action of the author: their current authority
	// replaces the one the item was queued with.
	authority := encodeAuthority(b.currentAuthority(ctx, userID, chatID, auth.OriginalCredentialFromContext(ctx)))
	if err := b.promoteSentNow(ctx, chatID, itemID, userID, authority); err != nil {
		return false, asQueueActionError(err)
	}
	b.broadcastQueue(chatID)
	item, ok, busy, err := b.claimWhileIdle(ctx, chatID)
	if err != nil || !ok {
		if busy || err != nil {
			// The holder may have settled the queue before the promotion, or
			// the claim failed (the author's connection closed): the message
			// is queued and must not wait for the sweep.
			b.drainUnlessBusy(chatID)
		}
		return false, err
	}
	go b.runQueuedItem(item)
	return true, nil
}

// promoteSentNow promotes an item for "Send now". When the chat's slot is
// held, the turn that holds it may have failed and shown the queue as paused
// already: it is told not to pause this item again.
func (b *Bridge) promoteSentNow(ctx context.Context, chatID, itemID, userID, authority string) error {
	b.sendNowMu.Lock()
	defer b.sendNowMu.Unlock()
	if _, err := b.queue.PromoteWithAuthority(ctx, chatID, itemID, userID, authority); err != nil {
		return err
	}
	b.activeRunsMu.Lock()
	defer b.activeRunsMu.Unlock()
	if b.activeRuns[chatID] > 0 {
		b.sentNow[chatID] = append(b.sentNow[chatID], itemID)
	}
	return nil
}

// settleQueueBeforeRelease settles the queue of a chat whose turn owned its
// agent, while the turn still holds the agent (and the chat's slot). A Stop
// or any failure pauses the queue. After a success the queued items join
// the agent's mailbox (F6, single owner of starts): the agent's release
// then starts the oldest waiting message of all its chats, this chat's
// next one included, instead of this chat racing the mailbox for the agent.
func (b *Bridge) settleQueueBeforeRelease(chatID, agentID string, runErr error) {
	// A ledger capacity refusal is the agent being busy, not a failure of
	// this chat: the rest of the queue waits in the mailbox for the slot.
	if b.queue == nil || errors.Is(runErr, chatqueue.ErrNetworkContinuationUnavailable) || errors.Is(runErr, ErrChatCapacityUnavailable) {
		return
	}
	if runErr != nil {
		b.pauseQueue(chatID)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	b.markQueuedForAgent(ctx, chatID, agentID)
}

// releaseTurn frees the chat's run slot at the end of a turn. A turn that
// owned its agent and failed (or was stopped) pauses the chat's queue first,
// including messages queued since settleQueueBeforeRelease. The pause must not
// come after the release: a "Send now" may have started by then, and when it
// has to wait for the agent its message is queued again, so a late pause would
// stop the message the person has just sent.
//
// A "Send now" may also come between the two pauses. What was promoted before
// the failure has been paused by settleQueueBeforeRelease, so whatever in
// sentNow is still queued was sent after it: it stays queued and starts once
// the slot is free.
func (b *Bridge) releaseTurn(chatID string, turn *chatTurn, runErr error) {
	if b.queue == nil || !turn.claimed || runErr == nil ||
		errors.Is(runErr, chatqueue.ErrNetworkContinuationUnavailable) || errors.Is(runErr, ErrChatCapacityUnavailable) {
		b.markRunEnd(chatID)
		return
	}
	for {
		b.activeRunsMu.Lock()
		b.queueClaims[chatID] = true
		b.activeRunsMu.Unlock()
		b.sendNowMu.Lock()
		b.activeRunsMu.Lock()
		keep := slices.Clone(b.sentNow[chatID])
		b.activeRunsMu.Unlock()
		b.pauseQueue(chatID, keep...)
		b.sendNowMu.Unlock()
		if freed, sent := b.endPausedTurn(chatID); freed {
			if sent {
				go b.drainQueueFor(chatID, turn.agentID)
			}
			return
		}
	}
}

// endPausedTurn frees the slot unless a message was queued during the pause,
// which may have missed it: the turn then pauses again. sent reports that
// "Send now" left an item for the freed chat to start.
func (b *Bridge) endPausedTurn(chatID string) (freed, sent bool) {
	b.activeRunsMu.Lock()
	defer b.activeRunsMu.Unlock()
	owed := b.owedDrains[chatID]
	delete(b.owedDrains, chatID)
	if owed {
		return false, false
	}
	delete(b.queueClaims, chatID)
	sent = len(b.sentNow[chatID]) > 0
	b.freeSlotLocked(chatID)
	return true, sent
}

// afterQueuedTurn is called once a turn that owned the run slot returned
// and released the chat. Success continues the queue through the agent's
// mailbox (drainQueueFor), which also covers a message queued after the
// turn settled its queue. A Stop or any failure has paused it (releaseTurn).
func (b *Bridge) afterQueuedTurn(chatID, agentID string, runErr error) {
	if b.queue == nil || runErr != nil {
		return
	}
	go b.drainQueueFor(chatID, agentID)
}

func (b *Bridge) pauseQueue(chatID string, keep ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if n, err := b.queue.PauseChatExcept(ctx, chatID, keep); err != nil {
		b.logger.Warn("cannot pause chat queue", "chat_id", chatID, "error", err)
	} else if n > 0 {
		b.broadcastQueue(chatID)
	}
}

// markQueuedForAgent hands the chat's queued items to agentID's mailbox and
// reports whether there were any.
func (b *Bridge) markQueuedForAgent(ctx context.Context, chatID, agentID string) bool {
	if agentID == "" {
		return false
	}
	marked, err := b.queue.MarkQueuedForAgent(ctx, chatID, agentID)
	if err != nil {
		b.logger.Warn("cannot hand a chat's queue to its agent's mailbox", "chat_id", chatID, "agent_id", agentID, "error", err)
		return false
	}
	if marked {
		b.mailbox.setPending(agentID, true)
	}
	return marked
}

// drainQueue starts the next queued message of an idle chat (see
// drainQueueFor); the agent is the one the chat's queue already waits for.
func (b *Bridge) drainQueue(chatID string) {
	b.drainQueueFor(chatID, "")
}

// drainQueueFor continues the queue of an idle chat of agentID. The agent's
// mailbox is the single owner of starts: the chat's queued items join it
// and the mailbox starts the oldest waiting message of all the agent's
// chats, so a chat never overtakes an older waiting chat of its agent. With
// no agent given, the one the chat's queue already waits for is used; a
// chat whose agent is unknown (nothing of it waits in the mailbox) starts
// its next item directly, and an item that then meets its agent busy joins
// the mailbox.
func (b *Bridge) drainQueueFor(chatID, agentID string) {
	// A held slot drains the chat when it is freed: a run at its end, a
	// claim when it claimed nothing (runInFlightOrDrainOwed).
	if b.queue == nil || b.runInFlightOrDrainOwed(chatID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if agentID == "" {
		waitsFor, err := b.queue.ChatAgentWait(ctx, chatID)
		if err != nil {
			b.logger.Warn("cannot read the agent a chat's queue waits for", "chat_id", chatID, "error", err)
			return
		}
		agentID = waitsFor
	}
	if agentID != "" {
		if b.markQueuedForAgent(ctx, chatID, agentID) {
			b.WakeAgentMailbox(agentID)
		}
		return
	}
	item, ok, _, err := b.claimWhileIdle(ctx, chatID)
	if err != nil {
		b.logger.Warn("cannot claim the next queued message", "chat_id", chatID, "error", err)
		return
	}
	if !ok {
		return
	}
	b.runQueuedItem(item)
}

// claimWhileIdle claims the chat's next queued item while it holds the
// chat's run slot, and busy reports that a run of the chat holds it. A
// check of the slot before the claim is not enough: a turn can take the
// slot in between, save its own item (which lets ClaimNext pass the next
// one) and fail. Its pause then misses the item claimed here, which is
// starting and no longer queued, and that item would run behind the
// failure. Holding the slot during the claim means a claim sees either no
// turn of the chat or one that has settled its queue (a failed turn pauses
// it before it frees the slot).
//
// A message queued while the claim holds the slot sees the chat busy and
// leaves the drain to the run that holds it, but no run ends here: the
// claim records it (runInFlightOrDrainOwed) and, when it claimed nothing,
// drains the chat once it has freed the slot. The drain takes the route
// the new message needs (the agent's mailbox when it waits there).
func (b *Bridge) claimWhileIdle(ctx context.Context, chatID string) (item chatqueue.Item, ok, busy bool, err error) {
	if !b.tryMarkQueueClaim(chatID) {
		return chatqueue.Item{}, false, true, nil
	}
	item, ok, err = b.queue.ClaimNext(ctx, chatID)
	if b.claimHook != nil {
		b.claimHook(chatID)
	}
	if owed := b.endQueueClaim(chatID, ok); owed && !ok {
		go b.drainQueue(chatID)
	}
	return item, ok, false, err
}

// tryMarkQueueClaim takes the chat's run slot for a claim (tryMarkRunStart).
func (b *Bridge) tryMarkQueueClaim(chatID string) bool {
	b.activeRunsMu.Lock()
	defer b.activeRunsMu.Unlock()
	if b.activeRuns[chatID] > 0 {
		return false
	}
	b.activeRuns[chatID]++
	b.queueClaims[chatID] = true
	return true
}

// endQueueClaim frees the slot a claim took and reports whether a message
// was queued meanwhile. A claimed item is noted before the slot is free.
func (b *Bridge) endQueueClaim(chatID string, claimed bool) (owed bool) {
	b.activeRunsMu.Lock()
	defer b.activeRunsMu.Unlock()
	if claimed {
		b.claimedItems[chatID]++
	}
	owed = b.owedDrains[chatID]
	delete(b.owedDrains, chatID)
	delete(b.queueClaims, chatID)
	b.freeSlotLocked(chatID)
	return owed
}

// claimedItemSettled forgets a claimed item that started or went back.
func (b *Bridge) claimedItemSettled(chatID string) {
	b.activeRunsMu.Lock()
	defer b.activeRunsMu.Unlock()
	if b.claimedItems[chatID]--; b.claimedItems[chatID] <= 0 {
		delete(b.claimedItems, chatID)
	}
}

// claimedItemWaits reports whether a claimed item of the chat is about to start.
func (b *Bridge) claimedItemWaits(chatID string) bool {
	b.activeRunsMu.Lock()
	defer b.activeRunsMu.Unlock()
	return b.claimedItems[chatID] > 0
}

// drainUnlessBusy drains the chat's queue after a change to it, unless the
// chat's slot is held: a run drains it when it ends, a claim once it frees
// the slot (runInFlightOrDrainOwed).
func (b *Bridge) drainUnlessBusy(chatID string) {
	if !b.runInFlightOrDrainOwed(chatID) {
		go b.drainQueue(chatID)
	}
}

// runInFlightOrDrainOwed is runInFlight for a message just queued: when
// the slot is held by a claim rather than a run, the claim owes the chat a
// drain and the caller leaves it to the claim.
func (b *Bridge) runInFlightOrDrainOwed(chatID string) bool {
	b.activeRunsMu.Lock()
	defer b.activeRunsMu.Unlock()
	if b.activeRuns[chatID] == 0 {
		return false
	}
	if b.queueClaims[chatID] {
		b.owedDrains[chatID] = true
	}
	return true
}

// runQueuedItem runs one claimed item as its author and settles the row
// when the send did not save it. An item that lost its agent to work
// elsewhere wakes the agent's mailbox, which covers an agent that ended
// while the item was still starting (its own wake found nothing to start).
func (b *Bridge) runQueuedItem(item chatqueue.Item) {
	if agentID, _ := b.runClaimedItem(item); agentID != "" {
		b.WakeAgentMailbox(agentID)
	}
}

// runClaimedItem is runQueuedItem without the wake. waitsFor is the agent
// the item went back to waiting for, "" when it did not. The mailbox waker
// uses it directly: it looks again itself when a wake arrives, and must not
// wake itself into a loop while the agent stays busy for a reason the run
// lock does not show. retryLater: the item went back to queued for a
// delayed retry of its own (its author's run still holds the key, the host's
// resolver was unreachable, or a network continuation's passing failure), so
// the waker must not claim it again at once.
func (b *Bridge) runClaimedItem(item chatqueue.Item) (waitsFor string, retryLater bool) {
	settled := sync.OnceFunc(func() { b.claimedItemSettled(item.ChatID) })
	defer settled()
	b.broadcastQueue(item.ChatID)
	authority := decodeAuthority(item.Authority)
	if authority == nil || authority.UserID != item.UserID || authority.ChatID != item.ChatID {
		if item.NetworkContinuation {
			b.retireQueuedNetworkContinuation(item)
			return
		}
		// Nothing to resume on: only the author's own "Send now" runs it.
		b.refuseQueuedItem(item, chatqueue.NotRunAuthorityRequired, nil)
		return
	}
	opt := v5ServerRunOptions()
	opt.MaxTurns, opt.QueuedItemID = item.MaxTurns, item.ID
	// Only named in the saved echo. The send was accepted when it was queued:
	// with QueuedItemID set it is not reserved again (dedupeEligible) and is
	// never answered as a repeat of itself.
	opt.ClientMessageID = item.ClientMessageID
	opt.NetworkContinuation = item.NetworkContinuation
	opt.HumanAuthority = authority
	turn := &chatTurn{itemStarted: settled}
	err := b.runServerTurn(item.UserID, item.ChatID, item.Content, opt, turn)
	if !item.NetworkContinuation && errors.Is(err, errQueuedAppendUnsettled) {
		// Leave the claim in starting until its durable transcript is reconciled.
		b.logger.Warn("queued transcript write requires recovery", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
		return
	}
	if item.NetworkContinuation && (errors.Is(err, chatqueue.ErrNetworkContinuationUnavailable) || errors.Is(err, ErrHumanAuthorityRefused)) {
		b.retireQueuedNetworkContinuation(item)
		return
	}
	if errors.Is(err, ErrHumanAuthorityRefused) {
		b.refuseQueuedItem(item, chatqueue.NotRunAuthorityRevoked, err)
		return
	}
	if errors.Is(err, errServerRunKeyHeld) {
		b.retryAfterKeyHolder(item)
		return "", true
	}
	b.clearKeyRetry(item.ChatID)
	if turn.stopAsked && !turn.claimed {
		b.pauseBehindStop(item.ChatID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if _, getErr := b.queue.Get(ctx, item.ChatID, item.ID); errors.Is(getErr, chatqueue.ErrNotFound) {
		// Saved as a transcript message: the turn's own outcome already
		// continued or paused the queue (afterQueuedTurn), except when the
		// send was refused after saving (kept as not run), which must stop
		// the queue too. A message kept waiting for a model credential
		// does not: the items behind it stay queued and run after it
		// (chatqueue.ClaimNext holds them), and other chats go on.
		var notRun *ws.MessageNotRun
		if errors.As(err, &notRun) && !errors.Is(err, ErrChatCapacityUnavailable) {
			if notRun.Code == notRunCredentialCode {
				if held, _ := b.queue.HeldByCredentialWait(ctx, item.ChatID); held {
					b.broadcastQueue(item.ChatID)
					return
				}
			}
			// A turn that owned the slot paused the queue before it freed
			// it (releaseTurn); by now "Send now" may have resumed it.
			if turn.claimed {
				return
			}
			if n, _ := b.queue.PauseChat(ctx, item.ChatID); n > 0 {
				b.broadcastQueue(item.ChatID)
			}
		}
		return
	}
	if turn.stopAsked {
		// Stopped before it was saved: it must not start by itself later.
		if item.NetworkContinuation {
			b.retireQueuedNetworkContinuation(item)
			return "", false
		}
		if relErr := b.queue.Release(ctx, item.ChatID, item.ID, chatqueue.StatePaused); relErr != nil {
			b.logger.Warn("cannot pause a stopped queued message", "chat_id", item.ChatID, "item_id", item.ID, "error", relErr)
		}
		b.broadcastQueue(item.ChatID)
		b.drainUnlessBusy(item.ChatID)
		return "", false
	}
	if resolverUnreachable(err) {
		// The host did not answer (its HTTP server is not listening yet
		// after a restart): nothing was decided about the message, so it
		// keeps its place instead of pausing the chat, and its chat is
		// drained again shortly. The credential wait sweep's mailbox wake
		// is the backstop.
		if relErr := b.queue.Release(ctx, item.ChatID, item.ID, chatqueue.StateQueued); relErr != nil {
			b.logger.Warn("cannot return a queued message to the queue", "chat_id", item.ChatID, "item_id", item.ID, "error", relErr)
		}
		b.logger.Info("queued message did not start: host unreachable; retrying", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
		b.broadcastQueue(item.ChatID)
		time.AfterFunc(resolverRetryDelay, func() { b.drainQueue(item.ChatID) })
		return "", true
	}
	if item.NetworkContinuation && b.retryNetworkContinuation(item, err) {
		// Nobody is at the keyboard for a continuation: pausing the chat on a
		// passing failure (agent busy elsewhere, no capacity) would strand it
		// until a person resumes it by hand. Keep it queued; the network wake
		// sweep retries it on its next pass.
		if relErr := b.queue.Release(ctx, item.ChatID, item.ID, chatqueue.StateQueued); relErr != nil {
			b.logger.Warn("cannot return a network continuation to the queue", "chat_id", item.ChatID, "item_id", item.ID, "error", relErr)
		}
		b.logger.Info("network continuation did not start; retrying on the next sweep", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
		b.broadcastQueue(item.ChatID)
		return "", true
	}
	if errors.Is(err, ErrAgentBusyElsewhere) {
		// The agent works on another chat or run: the item keeps its place
		// and waits in the mailbox for the agent's release.
		return b.returnToMailbox(ctx, item), false
	}
	next := chatqueue.StatePaused
	if errors.Is(err, ws.ErrAgentBusy) && !errors.Is(err, ErrAgentBusyElsewhere) {
		// This chat got a new run between the claim and the send: the item
		// keeps its place and that run's end drains it.
		next = chatqueue.StateQueued
	}
	if relErr := b.queue.Release(ctx, item.ChatID, item.ID, next); relErr != nil {
		b.logger.Warn("cannot return a queued message to the queue", "chat_id", item.ChatID, "item_id", item.ID, "error", relErr)
	}
	if next == chatqueue.StatePaused {
		if !turn.claimed {
			_, _ = b.queue.PauseChat(ctx, item.ChatID)
		} else {
			// The turn paused the queue and freed the chat (releaseTurn)
			// while this item was still starting, which kept a message
			// sent or queued since then from starting.
			go b.drainQueueFor(item.ChatID, turn.agentID)
		}
		b.logger.Info("queued message did not start; queue paused", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
	} else {
		b.drainUnlessBusy(item.ChatID)
	}
	b.broadcastQueue(item.ChatID)
	return "", false
}

// returnToMailbox puts a claimed item that lost its agent back to queued and
// returns the agent it waits for. The send marked the chat as waiting for
// the agent before it returned, so the row names the agent.
func (b *Bridge) returnToMailbox(ctx context.Context, item chatqueue.Item) string {
	if err := b.queue.Release(ctx, item.ChatID, item.ID, chatqueue.StateQueued); err != nil {
		b.logger.Warn("cannot return a queued message to the queue", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
	}
	b.broadcastQueue(item.ChatID)
	if it, err := b.queue.Get(ctx, item.ChatID, item.ID); err == nil && it.AgentID != "" {
		return it.AgentID
	}
	return item.AgentID
}

func (b *Bridge) retireQueuedNetworkContinuation(item chatqueue.Item) {
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if err := b.queue.RetireNetworkContinuation(ctx, item.ChatID, item.ID); err != nil {
		b.logger.Warn("cannot retire network continuation", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
	}
	b.broadcastQueue(item.ChatID)
	b.drainUnlessBusy(item.ChatID)
}

// refuseQueuedItem returns a claimed item to paused with the reason it did
// not run, and moves on to the next item.
func (b *Bridge) refuseQueuedItem(item chatqueue.Item, reason string, cause error) {
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if err := b.queue.Refuse(ctx, item.ChatID, item.ID, reason); err != nil {
		b.logger.Warn("cannot mark a queued message as not run", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
	}
	b.logger.Info("queued message not run", "chat_id", item.ChatID, "item_id", item.ID, "reason", reason, "error", cause)
	b.broadcastQueue(item.ChatID)
	b.drainUnlessBusy(item.ChatID)
}

// resolverRetryDelay: how long a queued item that could not reach the host's
// resolver (its HTTP server not listening yet after a restart) waits before
// its chat's queue is drained again.
var resolverRetryDelay = 5 * time.Second

// errServerRunKeyHeld: the author's own socket run of the chat still holds
// its cancel registration, so the server cannot run on their behalf yet.
var errServerRunKeyHeld = fmt.Errorf("author's run still registered: %w", ws.ErrAgentBusy)

// Retrying after errServerRunKeyHeld: the holder's own run end drains the
// queue (afterQueuedTurn); the delayed drain only covers a holder whose end
// never reaches this bridge. Bounded, then the item pauses for "Send now".
var (
	keyRetryBase = 2 * time.Second
	keyRetryMax  = 5
)

func (b *Bridge) retryAfterKeyHolder(item chatqueue.Item) {
	b.keyRetryMu.Lock()
	if b.keyRetries == nil {
		b.keyRetries = map[string]int{}
	}
	b.keyRetries[item.ChatID]++
	n := b.keyRetries[item.ChatID]
	b.keyRetryMu.Unlock()
	if n > keyRetryMax {
		b.clearKeyRetry(item.ChatID)
		b.refuseQueuedItem(item, chatqueue.NotRunAuthorBusy, errServerRunKeyHeld)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if err := b.queue.Release(ctx, item.ChatID, item.ID, chatqueue.StateQueued); err != nil {
		b.logger.Warn("cannot return a queued message to the queue", "chat_id", item.ChatID, "item_id", item.ID, "error", err)
	}
	b.broadcastQueue(item.ChatID)
	time.AfterFunc(keyRetryBase<<(n-1), func() { b.drainQueue(item.ChatID) })
}

// networkContinuationRetryMax bounds how often a continuation that keeps
// failing for another reason than a busy agent goes back to the queue. Past
// it the chat pauses like any queued message, so the failure is visible and
// later messages are not held behind it.
const networkContinuationRetryMax = 5

func (b *Bridge) retryNetworkContinuation(item chatqueue.Item, err error) bool {
	if errors.Is(err, ws.ErrAgentBusy) || errors.Is(err, ErrAgentBusyElsewhere) {
		return true
	}
	b.keyRetryMu.Lock()
	defer b.keyRetryMu.Unlock()
	if b.continuationFailures == nil {
		b.continuationFailures = map[string]int{}
	}
	b.continuationFailures[item.ID]++
	if b.continuationFailures[item.ID] <= networkContinuationRetryMax {
		return true
	}
	delete(b.continuationFailures, item.ID)
	return false
}

func (b *Bridge) clearKeyRetry(chatID string) {
	b.keyRetryMu.Lock()
	delete(b.keyRetries, chatID)
	b.keyRetryMu.Unlock()
}

// v5ServerRunOptions are the opt-ins of a run the server starts for a queued
// message or a credential wait. Both exist only because a Chat v5 client
// opted in (queue_if_busy, defer_on_missing_credential), and that client
// sends every v5 opt-in.
func v5ServerRunOptions() ws.ChatMessageOption {
	return ws.ChatMessageOption{DeferOnMissingCredential: true, NativeAttachments: true, StreamReasoning: true}
}

type nopSessionRun struct{}

func (nopSessionRun) Emit(ws.ChatEvent) {}
func (nopSessionRun) End()              {}

func registerServerTurn(host QueueRunHost, userID, chatID string, stop *ws.RunStop) (func(error), bool) {
	if h, ok := host.(interface {
		RegisterStoppableRun(userID, chatID string, stop *ws.RunStop) (func(error), bool)
	}); ok {
		return h.RegisterStoppableRun(userID, chatID, stop)
	}
	return host.RegisterServerRun(userID, chatID, func() { _ = stop.Request() })
}

// runServerTurn runs one turn on a person's behalf through the ordinary
// HandleChatMessage path, streaming on the chat's session channel and
// registered so that person's Stop cancels it like a run they started.
func (b *Bridge) runServerTurn(userID, chatID, content string, opt ws.ChatMessageOption, turn *chatTurn) error {
	host := b.queueHost
	base := context.Background()
	if host != nil {
		base = host.ServerRunContext()
	}
	ctx, stop := ws.NewRunStop(base)
	defer stop.End()
	b.storeEarlyStop(ctx, chatID, opt, "") // before anybody can reach the stop
	defer func() { turn.stopAsked = ws.StopRequested(ctx) }()
	release := func(error) {}
	if host != nil {
		registered := false
		for range serverRunRegisterAttempts {
			r, ok := registerServerTurn(host, userID, chatID, stop)
			if ok {
				release, registered = r, true
				break
			}
			// The author's own socket run of this chat is still
			// unwinding; it releases its registration right after it
			// returns.
			time.Sleep(serverRunRegisterBackoff)
		}
		if !registered {
			return fmt.Errorf("chat %s: %w", chatID, errServerRunKeyHeld)
		}
	}
	var (
		run           ws.SessionRun
		once          sync.Once
		mu            sync.Mutex
		streamedError bool
	)
	emit := func(ev ws.ChatEvent) {
		once.Do(func() {
			if host != nil {
				run = host.BeginSessionRun(chatID)
			} else {
				run = nopSessionRun{}
			}
		})
		if ev.ReportsFailure() {
			mu.Lock()
			streamedError = true
			mu.Unlock()
		}
		run.Emit(ev)
	}
	err := b.handleTurn(ctx, userID, chatID, content, emit, turn, opt)
	release(err)
	if run != nil {
		switch {
		case err == nil || ws.StreamAlreadyEnded(err):
		case ctx.Err() != nil || ws.EndedByStop(err) || errors.Is(err, ws.ErrCrewProvisioning):
			run.Emit(ws.ChatEvent{Type: "done"})
		default:
			mu.Lock()
			said := streamedError
			mu.Unlock()
			if !said {
				run.Emit(ws.ChatEvent{Type: "error", Content: "an error occurred processing your message"})
			}
			run.Emit(ws.ChatEvent{Type: "done"})
		}
		run.End()
	}
	return err
}

// keepWaitingForCredential saves the message as not run because the agent
// has no model credential, records the wait, and tells the chat. The note
// promises an answer only when the wait was recorded.
func (b *Bridge) keepWaitingForCredential(
	ctx context.Context,
	info *ChatInfo,
	userID, chatID, messageID, provider string,
	streamFn func(ws.ChatEvent),
	keep func(refusal error, code, reason string, noteMeta map[string]any) (error, map[string]any),
	opt ws.ChatMessageOption,
	stopped func() error,
) error {
	waiting := info.HumanAuthority != nil &&
		b.queue.AddWait(ctx, chatqueue.Wait{ChatID: chatID, MessageID: messageID, UserID: userID, AgentID: info.AgentID, Provider: provider, Authority: encodeAuthority(info.HumanAuthority)}) == nil
	if waiting {
		// From here on a stop takes the wait along. One that came just before
		// did not know of it.
		b.storeEarlyStop(ctx, chatID, opt, messageID)
	}
	if ws.StopRequested(ctx) {
		if err := b.queue.DeleteWait(context.WithoutCancel(ctx), chatID, messageID); err != nil {
			b.logger.Error("a stopped message still waits for its model login", "chat_id", chatID, "message_id", messageID, "error", err)
		}
		return stopped()
	}
	text := credentialWaitText(info, waiting)
	noteMeta := map[string]any{"reason": notRunCredentialCode, "waiting_for_credential": waiting}
	if provider != "" {
		noteMeta["provider"] = provider
	}
	addExpiredLoginMeta(noteMeta, info)
	refusal, kept := keep(fmt.Errorf("agent %s has no model credential", info.AgentID), notRunCredentialCode, text, noteMeta)
	if kept == nil && waiting {
		// The message was not saved, so nothing can run later.
		_ = b.queue.DeleteWait(context.WithoutCancel(ctx), chatID, messageID)
		waiting = false
		text = credentialWaitText(info, false)
	}
	meta := map[string]any{"reason": notRunCredentialCode, "code": notRunCredentialCode, "waiting_for_credential": waiting, "agent_slug": info.AgentSlug, "crew_slug": info.CrewSlug}
	if provider != "" {
		meta["provider"] = provider
	}
	addExpiredLoginMeta(meta, info)
	for k, v := range kept {
		if _, taken := meta[k]; !taken {
			meta[k] = v
		}
	}
	if ws.StopRequested(ctx) {
		return stopped()
	}
	streamFn(ws.ChatEvent{Type: "error", Content: text, Metadata: meta})
	return refusal
}

// credentialWaitText is the note of a message kept because the agent has no
// model credential. When a provider login expired it says which one and
// what fixes it, by name only: internal IDs stay in the metadata.
func credentialWaitText(info *ChatInfo, waiting bool) string {
	if len(info.ExpiredLogins) == 0 {
		if waiting {
			return credentialWaitAnsweredText
		}
		return credentialWaitResendText
	}
	text := orchestrator.ExpiredLoginMessage(info.ExpiredLogins)
	if waiting {
		return text + " Your message is kept and will be answered after that."
	}
	return text + " Your message is kept. Send it again after that."
}

// addExpiredLoginMeta marks a not-run note whose model credential is missing
// because a provider login expired: login_expired, whether only a new login
// fixes it, and the re-login action. Every reader of the chat sees the note,
// so it carries no credential IDs; the action leads an administrator to the
// provider logins, where the expired one is marked.
func addExpiredLoginMeta(meta map[string]any, info *ChatInfo) {
	if len(info.ExpiredLogins) == 0 {
		return
	}
	relogin := false
	for _, l := range info.ExpiredLogins {
		relogin = relogin || l.NeedsRelogin
	}
	meta["login_expired"] = true
	meta["login_needs_relogin"] = relogin
	meta["action"] = "relogin"
}

// credentialMissingNotStartedText answers a send that cannot be kept (Answer
// again, a page or document request) while the model credential is missing.
const credentialMissingNotStartedText = "This agent can't run yet: no model credential it can use is set up for it. Nothing was started. Try again after the credential is added and assigned to this agent."

// refuseMissingCredential answers a send that cannot be kept for later: no
// run starts, so no run approval is requested for it.
func refuseMissingCredential(info *ChatInfo, provider string, streamFn func(ws.ChatEvent)) error {
	meta := map[string]any{"reason": notRunCredentialCode, "code": notRunCredentialCode, "waiting_for_credential": false, "agent_slug": info.AgentSlug, "crew_slug": info.CrewSlug}
	if provider != "" {
		meta["provider"] = provider
	}
	addExpiredLoginMeta(meta, info)
	text := credentialMissingNotStartedText
	if len(info.ExpiredLogins) > 0 {
		text = orchestrator.ExpiredLoginMessage(info.ExpiredLogins) + " Nothing was started. Try again after that."
	}
	streamFn(ws.ChatEvent{Type: "error", Content: text, Metadata: meta})
	return fmt.Errorf("agent %s has no model credential: %w", info.AgentID, ErrModelCredentialMissing)
}

// ErrModelCredentialMissing: the send started no run because the agent has
// no model credential it can use.
var ErrModelCredentialMissing = errors.New("model credential missing")

// PokeCredentialWaits asks the sweeper to look at waiting messages now
// (a credential was just added). Never blocks.
func (b *Bridge) PokeCredentialWaits() {
	select {
	case b.credentialWake <- struct{}{}:
	default:
	}
}

// StartCredentialWaitSweeper runs until ctx ends: on every poke, and every
// credentialWaitSweepInterval as a fallback for credential paths that do
// not poke, it starts waiting messages whose agent now has a credential.
func (b *Bridge) StartCredentialWaitSweeper(ctx context.Context) {
	if b.queue == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(credentialWaitSweepInterval)
		defer ticker.Stop()
		// Chats that waited for their agent before a restart start now.
		b.wakeWaitingMailboxes(ctx)
		b.pokePlaceWaits()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-b.credentialWake:
			}
			if chatQueueHeld() {
				// Held work stays as it is; the first tick after the hold
				// is resumed picks it up.
				continue
			}
			b.SweepCredentialWaits(ctx)
			b.pokePlaceWaits()
			// Answered ask_person questions whose delivery timer was lost
			// (a restart) or whose queue was full.
			b.SweepAskFollowups(ctx)
			chats, err := b.queue.QueueReadyNetworkRuns(ctx)
			if err != nil {
				b.logger.Warn("resume network waits", "error", err)
			}
			for _, chat := range chats {
				b.broadcastQueue(chat)
				b.drainUnlessBusy(chat)
			}
			// Backstops for a mailbox wake and for a drain that never came.
			b.wakeWaitingMailboxes(ctx)
			b.drainStrandedChats(ctx, strandedAfter)
		}
	}()
}

// strandedAfter is how long a queued message may wait unchanged before the
// sweep looks after it. It is longer than every delayed retry of a queued
// item (keyRetryBase, resolverRetryDelay).
const strandedAfter = time.Minute

// drainStrandedChats drains idle chats whose queued messages wait for no
// agent, so no mailbox wake finds them. The end of the chat's run starts or
// pauses them; this is the backstop for one that did neither. A chat whose
// run is live is left to that run.
func (b *Bridge) drainStrandedChats(ctx context.Context, after time.Duration) {
	chats, err := b.queue.UnmarkedQueuedChats(ctx, after, 50)
	if err != nil {
		b.logger.Warn("cannot list chats with stranded messages", "error", err)
		return
	}
	for _, chatID := range chats {
		if !b.runInFlight(chatID) {
			b.logger.Warn("a queued message was left behind; starting it", "chat_id", chatID)
			b.drainUnlessBusy(chatID)
		}
	}
}

// SweepCredentialWaits starts every waiting message whose agent's model
// credential is no longer missing. Each wait is claimed in one conditional
// update, so it starts at most once however many sweeps overlap.
func (b *Bridge) SweepCredentialWaits(ctx context.Context) int {
	if b.queue == nil || chatQueueHeld() {
		// While the queue hold is on, waits are neither started, expired
		// nor refused: they stay waiting until the hold is resumed.
		return 0
	}
	resolver, ok := b.resolver.(HumanChatResolver)
	if !ok {
		return 0
	}
	b.expireCredentialWaits(ctx)
	waits, err := b.queue.WaitingWaits(ctx, 50)
	if err != nil {
		b.logger.Warn("cannot list credential waits", "error", err)
		return 0
	}
	started := 0
	for _, w := range waits {
		if b.startWait(ctx, resolver, w, func(info *ChatInfo) bool {
			return orchestrator.ModelCredentialReadiness(info.CLIAdapter, info.LLMProvider, info.LLMModel, info.Credentials).State != orchestrator.ModelCredentialMissing &&
				!orchestrator.ExpiredLoginBlocksRun(info.CLIAdapter, info.LLMProvider, info.LLMModel, info.Credentials, info.ExpiredLogins)
		}) {
			started++
		}
	}
	return started
}

// startWait starts one waiting message when ready says its agent can run now.
// A wait that can never run is ended with a note.
func (b *Bridge) startWait(ctx context.Context, resolver HumanChatResolver, w chatqueue.Wait, ready func(*ChatInfo) bool) bool {
	if b.runInFlight(w.ChatID) {
		b.waitChecked(ctx, w)
		return false
	}
	if w.Authority == "" {
		// Kept before waits recorded the sender's authority: nothing
		// was revoked, there is just nothing to run it on.
		b.endUnattributedWait(ctx, w)
		return false
	}
	authority := decodeAuthority(w.Authority)
	if authority == nil || authority.UserID != w.UserID || authority.ChatID != w.ChatID {
		b.refuseCredentialWait(ctx, w, nil)
		return false
	}
	info, err := resolver.ResolveHumanChat(chataudience.WithReceipt(ctx, authority), w.UserID, w.ChatID)
	if err != nil {
		if authorityRefusal(err) {
			b.refuseCredentialWait(ctx, w, err)
			return false
		}
		b.waitChecked(ctx, w)
		return false
	}
	if !ready(info) {
		b.waitChecked(ctx, w)
		return false
	}
	runs, err := b.queue.MessageRuns(ctx, w.ChatID, w.MessageID)
	if err != nil {
		b.logger.Warn("cannot tell whether a kept message ran before", "chat_id", w.ChatID, "error", err)
		b.waitChecked(ctx, w)
		return false
	}
	claimed, err := b.queue.ClaimWait(ctx, w.ChatID, w.MessageID)
	if err != nil || !claimed {
		return false
	}
	b.placeHeld.Delete(w.MessageID)
	if w.Reason == chatqueue.WaitPlace {
		b.pausePlaceWait(w.MessageID)
	}
	b.broadcastQueue(w.ChatID) // it can no longer be taken back
	if len(runs) > 0 {
		// The server stopped during its run. What the agent did is not
		// known, so only a person starts it again.
		b.endStartedWait(ctx, w)
		return false
	}
	go b.runCredentialWait(w)
	return true
}

// endStartedWait ends a claimed wait whose message started a run before, and
// says so unless the chat already tells how that run ended.
func (b *Bridge) endStartedWait(ctx context.Context, w chatqueue.Wait) {
	_, err := b.endKeptPromise(ctx, w.ChatID, w.MessageID, notRunStartedBeforeReason)
	if err == nil {
		err = b.queue.DeleteWait(ctx, w.ChatID, w.MessageID)
	} else if rerr := b.queue.ReleaseWait(ctx, w.ChatID, w.MessageID); rerr != nil {
		err = rerr
	}
	if err != nil {
		b.logger.Warn("cannot end a kept message that ran before", "chat_id", w.ChatID, "message_id", w.MessageID, "error", err)
	}
	b.broadcastQueue(w.ChatID)
	b.drainUnlessBusy(w.ChatID)
}

// waitChecked moves a wait the sweep left waiting behind the others.
func (b *Bridge) waitChecked(ctx context.Context, w chatqueue.Wait) {
	if w.Reason == chatqueue.WaitPlace {
		return // these keep the order they came in
	}
	if err := b.queue.MarkWaitChecked(ctx, w.ChatID, w.MessageID); err != nil {
		b.logger.Warn("cannot mark a credential wait checked", "chat_id", w.ChatID, "error", err)
	}
}

// expireCredentialWaits ends waits older than credentialWaitMaxAge: the
// promise "will be answered after that" no longer holds, so the chat gets a
// note saying so and the person can send the message again.
func (b *Bridge) expireCredentialWaits(ctx context.Context) {
	expired, err := b.queue.ExpiredWaits(ctx, time.Now().Add(-credentialWaitMaxAge), 50)
	if err != nil {
		b.logger.Warn("cannot list expired credential waits", "error", err)
		return
	}
	for _, w := range expired {
		// The claim makes exactly one sweep own the expiry.
		claimed, err := b.queue.ClaimWait(ctx, w.ChatID, w.MessageID)
		if err != nil || !claimed {
			continue
		}
		if b.convStore != nil {
			if err := b.convStore.Append(ctx, w.ChatID, conversation.Message{
				ID:        "credwait-expired-" + w.MessageID,
				Role:      conversation.RoleSystem,
				Content:   credentialWaitExpiredText,
				Parts:     []conversation.Part{{Type: "error", Content: credentialWaitExpiredText}},
				Metadata:  map[string]any{"reason": notRunCredentialCode, "waiting_for_credential": false, "credential_wait_expired": true, "message_id": w.MessageID},
				Timestamp: time.Now().UTC(),
			}); err != nil {
				// Keep the promise until the note can be written.
				_ = b.queue.ReleaseWait(ctx, w.ChatID, w.MessageID)
				b.logger.Warn("cannot note an expired credential wait", "chat_id", w.ChatID, "error", err)
				continue
			}
			if err := b.resolver.IncrementMessageCount(ctx, w.ChatID, 1); err != nil {
				b.logger.Warn("increment message count (credential wait expired)", "chat_id", w.ChatID, "error", err)
			}
		}
		if err := b.queue.DeleteWait(ctx, w.ChatID, w.MessageID); err != nil {
			b.logger.Warn("cannot delete an expired credential wait", "chat_id", w.ChatID, "error", err)
		}
	}
}

// credentialWaitRefusedText ends a wait whose sender's authority no longer
// holds: the promise "will be answered after that" is withdrawn.
const credentialWaitRefusedText = "This message will not be answered automatically: the sign-in or access it was sent with is no longer valid. Send it again if it is still needed."

// refuseCredentialWait claims a wait, notes in the chat that it will not run,
// and removes it. Without a claim another sweep owns it.
func (b *Bridge) refuseCredentialWait(ctx context.Context, w chatqueue.Wait, cause error) {
	if claimed, err := b.queue.ClaimWait(ctx, w.ChatID, w.MessageID); err != nil || !claimed {
		return
	}
	b.endRefusedWait(ctx, w, cause)
}

// endRefusedWait notes a claimed wait as not run and deletes it.
func (b *Bridge) endRefusedWait(ctx context.Context, w chatqueue.Wait, cause error) {
	b.logger.Info("credential wait not run: sender authority no longer holds", "chat_id", w.ChatID, "message_id", w.MessageID, "error", cause)
	if b.convStore != nil {
		if err := b.convStore.Append(ctx, w.ChatID, conversation.Message{
			ID:        "credwait-refused-" + w.MessageID,
			Role:      conversation.RoleSystem,
			Content:   credentialWaitRefusedText,
			Parts:     []conversation.Part{{Type: "error", Content: credentialWaitRefusedText}},
			Metadata:  map[string]any{"reason": "authority_revoked", "waiting_for_credential": false, "credential_wait_refused": true, "message_id": w.MessageID},
			Timestamp: time.Now().UTC(),
		}); err != nil {
			b.logger.Warn("cannot note a refused credential wait", "chat_id", w.ChatID, "error", err)
		} else if err := b.resolver.IncrementMessageCount(ctx, w.ChatID, 1); err != nil {
			b.logger.Warn("increment message count (credential wait refused)", "chat_id", w.ChatID, "error", err)
		}
	}
	if err := b.queue.DeleteWait(ctx, w.ChatID, w.MessageID); err != nil {
		b.logger.Warn("cannot delete a refused credential wait", "chat_id", w.ChatID, "error", err)
	}
	b.broadcastQueue(w.ChatID)
}

// credentialWaitUnattributedText ends a wait kept before waits recorded the
// sender's authority. Nothing was revoked; the person only has to send it.
const credentialWaitUnattributedText = "This message was kept before an update and will not run on its own. Send it again to run it."

// endUnattributedWait claims a wait that has no recorded authority, notes in
// the chat that it needs sending again, and ends the automatic run. The saved
// message itself stays in the transcript.
func (b *Bridge) endUnattributedWait(ctx context.Context, w chatqueue.Wait) {
	if claimed, err := b.queue.ClaimWait(ctx, w.ChatID, w.MessageID); err != nil || !claimed {
		return
	}
	b.logger.Info("credential wait has no sender authority; asking to send it again", "chat_id", w.ChatID, "message_id", w.MessageID)
	if b.convStore != nil {
		if err := b.convStore.Append(ctx, w.ChatID, conversation.Message{
			ID:        "credwait-resend-" + w.MessageID,
			Role:      conversation.RoleSystem,
			Content:   credentialWaitUnattributedText,
			Parts:     []conversation.Part{{Type: "text", Content: credentialWaitUnattributedText}},
			Metadata:  map[string]any{"reason": chatqueue.NotRunAuthorityRequired, "waiting_for_credential": false, "send_again": true, "message_id": w.MessageID},
			Timestamp: time.Now().UTC(),
		}); err != nil {
			b.logger.Warn("cannot note an unattributed credential wait", "chat_id", w.ChatID, "error", err)
			// Without the note the person would not know: keep waiting.
			_ = b.queue.ReleaseWait(ctx, w.ChatID, w.MessageID)
			return
		} else if err := b.resolver.IncrementMessageCount(ctx, w.ChatID, 1); err != nil {
			b.logger.Warn("increment message count (unattributed credential wait)", "chat_id", w.ChatID, "error", err)
		}
	}
	if err := b.queue.DeleteWait(ctx, w.ChatID, w.MessageID); err != nil {
		b.logger.Warn("cannot end an unattributed credential wait", "chat_id", w.ChatID, "error", err)
	}
	b.broadcastQueue(w.ChatID)
}

// credentialWaitPrepTimeout bounds the ledger writes before the replayed run
// starts. A variable so a test can let it lapse during the run.
var credentialWaitPrepTimeout = ledgerWriteTimeout

// runCredentialWait replays the saved message through "Send again".
func (b *Bridge) runCredentialWait(w chatqueue.Wait) {
	ctx, cancel := context.WithTimeout(context.Background(), credentialWaitPrepTimeout)
	defer cancel()
	opt := v5ServerRunOptions()
	opt.Metadata = map[string]any{ResendOfMetadataKey: w.MessageID}
	opt.HumanAuthority = decodeAuthority(w.Authority)
	if opt.HumanAuthority == nil {
		// Never start a run without the sender's receipt.
		if w.Authority == "" {
			if err := b.queue.ReleaseWait(ctx, w.ChatID, w.MessageID); err == nil {
				b.endUnattributedWait(ctx, w)
			}
			return
		}
		b.endRefusedWait(ctx, w, nil)
		return
	}
	cancel()
	err := b.runServerTurn(w.UserID, w.ChatID, "", opt, &chatTurn{})
	// The run can take far longer than a ledger write: settle the row with a
	// fresh deadline, or it stays "starting" (held in the chat list, and put
	// back to waiting by the next restart, which would send it again).
	after, cancelAfter := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancelAfter()
	b.settleCredentialWait(after, w, err)
	b.broadcastQueue(w.ChatID)
	// The items queued behind the wait were held while it existed; the
	// run's own end found them held, so start them now.
	b.drainUnlessBusy(w.ChatID)
	if w.Reason == chatqueue.WaitPlace {
		b.pokePlaceWaits() // the next one of this chat was held as well
	}
}

// settleCredentialWait records how a replayed credential wait ended.
func (b *Bridge) settleCredentialWait(ctx context.Context, w chatqueue.Wait, err error) {
	var notRun *ws.MessageNotRun
	switch {
	case errors.Is(err, ErrHumanAuthorityRefused):
		b.endRefusedWait(ctx, w, err)
	case errors.Is(err, ws.ErrWaitsForPlace):
		// Full again: keepWaitingForPlace set the row back to waiting.
	case errors.As(err, &notRun) && notRun.Code == notRunCredentialCode:
		// Still missing: keepWaitingForCredential set the row back to
		// waiting.
	case errors.Is(err, ws.ErrAgentBusy), errors.Is(err, errResendNoteMissing), errors.Is(err, errResendUndecided):
		// The agent was busy (here or elsewhere), or the sweep came between
		// recording the wait and writing its "will be answered" note: try
		// again on a later sweep.
		if w.Reason == chatqueue.WaitPlace && errors.Is(err, errResendNoteMissing) && !b.restorePlaceNote(ctx, w) {
			return // the sweeper's tick tries again
		}
		if rerr := b.queue.ReleaseWait(ctx, w.ChatID, w.MessageID); rerr != nil {
			b.logger.Warn("cannot release a credential wait", "chat_id", w.ChatID, "message_id", w.MessageID, "error", rerr)
		}
		if w.Reason == chatqueue.WaitPlace {
			time.AfterFunc(placeRetryDelay, b.pokePlaceWaits)
		}
	default:
		// It ran (answered or failed in its run), or it can no longer run
		// (refused for another reason, already answered, no longer this
		// person's): never again. A refusal is said in the chat first; while
		// it cannot be, the promise stands.
		reason := ""
		if notRun != nil {
			reason = notRun.Reason
		} else if errors.Is(err, ErrResendUnavailable) {
			reason = notRunUnavailableReason
		}
		if reason != "" {
			if _, nerr := b.endKeptPromise(ctx, w.ChatID, w.MessageID, reason); nerr != nil {
				b.logger.Warn("cannot note a kept message that did not run", "chat_id", w.ChatID, "message_id", w.MessageID, "error", nerr)
				if rerr := b.queue.ReleaseWait(ctx, w.ChatID, w.MessageID); rerr != nil {
					b.logger.Warn("cannot release a credential wait", "chat_id", w.ChatID, "message_id", w.MessageID, "error", rerr)
				}
				return
			}
		}
		if derr := b.queue.DeleteWait(ctx, w.ChatID, w.MessageID); derr != nil {
			b.logger.Warn("cannot end a credential wait that ran", "chat_id", w.ChatID, "message_id", w.MessageID, "error", derr)
		}
	}
}

// storedTurnAttachments resolves the files a turn names to stored uploads of
// this chat. A lookup failure never blocks the run: the paths remain in the
// message, and the agent is told what it would have been told before.
func (b *Bridge) storedTurnAttachments(ctx context.Context, info *ChatInfo, chatID, content string) []chatqueue.StoredAttachment {
	if b.attachmentLookup == nil {
		return nil
	}
	_, files := splitAttachmentBlock(content)
	if len(files) == 0 {
		return nil
	}
	stored, err := b.attachmentLookup.StoredChatAttachments(ctx, info.WorkspaceID, chatID, info.CrewID, info.AgentSlug, files)
	if err != nil {
		b.logger.Warn("cannot look up turn attachments", "chat_id", chatID, "error", err)
		return nil
	}
	return stored
}

// withholdUnreadable marks the files of stored that the run this turn starts
// may not read (chatqueue.RunFileAudience, the rule the server's doors apply):
// the agent is told only that such a file is not available, and its bytes are
// never read on the host. userID is the sender, whose authority the run
// carries. A failed check withholds every file: the rule fails closed.
func (b *Bridge) withholdUnreadable(ctx context.Context, info *ChatInfo, userID, chatID string, stored []chatqueue.StoredAttachment) []chatqueue.StoredAttachment {
	if len(stored) == 0 || b.attachmentLookup == nil || info == nil {
		return stored
	}
	ids := make([]string, 0, len(stored))
	for _, a := range stored {
		ids = append(ids, a.ID)
	}
	readable, err := b.attachmentLookup.RunReadableAttachments(ctx, info.WorkspaceID, runFileReader(info, userID, chatID), ids)
	if err != nil {
		b.logger.Warn("cannot check turn attachments for the run; withholding them", "chat_id", chatID, "error", err)
		readable = nil
	}
	out := make([]chatqueue.StoredAttachment, len(stored))
	for i, a := range stored {
		a.Withheld = !readable[a.ID]
		out[i] = a
	}
	return out
}

// runFileReader is a chat turn's run as chatqueue.RunFileAudience sees it. A
// turn sent in the chat is never a derived run.
func runFileReader(info *ChatInfo, userID, chatID string) chatqueue.RunFileReader {
	return chatqueue.RunFileReader{ChatID: chatID, AgentID: info.AgentID, PersonID: userID}
}

// privateChatFileCount is the number of files `crewship agent attachment list`
// shows this turn: only in a private chat a person started, under the same
// rule as every other run file path. A failure only leaves the hint out.
func (b *Bridge) privateChatFileCount(ctx context.Context, info *ChatInfo, userID, chatID string) int {
	if b.attachmentLookup == nil || info == nil || info.Visibility == "group" {
		return 0
	}
	n, err := b.attachmentLookup.PrivateChatFileCount(ctx, info.WorkspaceID, runFileReader(info, userID, chatID))
	if err != nil {
		b.logger.Warn("cannot count chat files", "chat_id", chatID, "error", err)
		return 0
	}
	return n
}

// claudeBlobReadLimit bounds the host read of a blob attachment for a native
// Claude Code block. It matches the adapter's per-block ceiling; anything
// larger stays on the attachment tool path.
const claudeBlobReadLimit = 3_700_000

// turnAttachments turns the stored uploads of this turn into the run's
// native attachments (B8). An output attachment is passed by its container
// path. A blob attachment has no container path; for Claude Code its image or
// PDF bytes are read here, on the host, so the adapter can send them as a
// content block without the file ever existing in the container.
func (b *Bridge) turnAttachments(info *ChatInfo, stored []chatqueue.StoredAttachment) []orchestrator.RunAttachment {
	out := make([]orchestrator.RunAttachment, 0, len(stored))
	for _, a := range stored {
		if a.Withheld {
			// Not this run's to read: no bytes, no path.
			continue
		}
		if a.Storage == chatqueue.StorageBlob {
			ra := orchestrator.RunAttachment{ID: a.ID, Filename: a.Filename, ContentType: a.ContentType, Size: a.Size}
			if info.CLIAdapter == "CLAUDE_CODE" && nativeBlobCandidate(a) {
				if data, err := b.attachmentLookup.ReadBlob(a, claudeBlobReadLimit); err == nil {
					ra.Data = data
				} else {
					b.logger.Info("attachment stays on the attachment tool path", "attachment_id", a.ID, "reason", err.Error())
				}
			}
			out = append(out, ra)
			continue
		}
		out = append(out, orchestrator.RunAttachment{
			AgentPath:   "/output/" + info.AgentSlug + "/" + a.RelPath,
			ContentType: a.ContentType,
			Size:        a.Size,
		})
	}
	return out
}

// nativeBlobCandidate reports whether a blob attachment is worth reading on the
// host for a native block: an image or a PDF within the block ceiling.
func nativeBlobCandidate(a chatqueue.StoredAttachment) bool {
	if a.Size <= 0 || a.Size > claudeBlobReadLimit {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(a.ContentType, ";", 2)[0]))
	if strings.HasPrefix(ct, "image/") || ct == "application/pdf" {
		return true
	}
	switch strings.ToLower(path.Ext(a.Filename)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".pdf":
		return ct == "" || ct == "application/octet-stream"
	}
	return false
}

// MessageAttachment is what the saved user message records about one file it
// carries (V15), so the conversation shows it again after a reload. The
// preview URL is the chat's own attachment route, which checks the reader's
// access to this chat on every request.
type MessageAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	Path        string `json:"path"`
	PreviewURL  string `json:"preview_url"`
}

// messageAttachments resolves the turn's attachment block to stored uploads
// of this chat for the saved message. Like turnAttachments, a failure only
// leaves the record out.
func (b *Bridge) messageAttachments(ctx context.Context, info *ChatInfo, chatID, content string) []MessageAttachment {
	stored := b.storedTurnAttachments(ctx, info, chatID, content)
	if len(stored) == 0 {
		return nil
	}
	// The download route is workspace-scoped like every agent chat route, and
	// an <img src> cannot send X-Workspace-ID, so the URL carries the query.
	query := ""
	if info.WorkspaceID != "" {
		query = "?workspace_id=" + url.QueryEscape(info.WorkspaceID)
	}
	out := make([]MessageAttachment, 0, len(stored))
	for _, a := range stored {
		out = append(out, MessageAttachment{
			ID: a.ID, Filename: a.Filename, ContentType: a.ContentType, SizeBytes: a.Size, Path: a.RelPath,
			PreviewURL: "/api/v1/agents/" + url.PathEscape(info.AgentID) + "/chats/" + url.PathEscape(chatID) + "/attachments/" + url.PathEscape(a.ID) + query,
		})
	}
	return out
}

// keepAttachmentBlock returns edited with the attachment block of original
// appended, when edited names no files of its own and original did.
func keepAttachmentBlock(edited, original string) string {
	if _, files := splitAttachmentBlock(edited); len(files) > 0 {
		return edited
	}
	text, files := splitAttachmentBlock(original)
	if len(files) == 0 {
		return edited
	}
	block := strings.TrimPrefix(original[len(text):], "\n\n")
	if body := strings.TrimSpace(edited); body != "" {
		return body + "\n\n" + block
	}
	return block
}

// messageRecordedAttachments reports whether a saved user message recorded
// the files it carried (V15, only with the Chat v5 opt-in).
func messageRecordedAttachments(metadata any) bool {
	meta, ok := metadata.(map[string]any)
	if !ok {
		return false
	}
	switch refs := meta["attachments"].(type) {
	case []any:
		return len(refs) > 0
	case []MessageAttachment:
		return len(refs) > 0
	}
	return false
}

// agentTurnContent is the turn as the agent receives it. The saved message
// names its files relative to the agent's output tree (attachments/...), but
// a run's working directory is its own subdirectory of that tree
// (/output/<slug>/runs/<runID>), where such a path does not exist. The agent
// is given the absolute paths instead; the saved message is unchanged.
// content is original plus whatever the send appended after it (a Page block).
func agentTurnContent(content, original, agentSlug string) string {
	return agentTurnContentWith(content, original, agentSlug, nil)
}

// agentTurnContentWith is agentTurnContent knowing which of the named files
// are blob-stored attachments (stored, from the chat's rows). Such a file is
// not in the container at all: the agent is told its id and the command that
// prints it, instead of a path that would not open. With no blob attachment
// the text is exactly agentTurnContent's.
func agentTurnContentWith(content, original, agentSlug string, stored []chatqueue.StoredAttachment) string {
	rest, ok := strings.CutPrefix(content, original)
	if !ok || agentSlug == "" || strings.ContainsAny(agentSlug, "/\\") || agentSlug == "." || agentSlug == ".." {
		return content
	}
	text, files := splitAttachmentBlock(original)
	if len(files) == 0 {
		return content
	}
	blobs := map[string]chatqueue.StoredAttachment{}
	withheld := map[string]chatqueue.StoredAttachment{}
	for _, a := range stored {
		switch {
		case a.Withheld:
			withheld[a.RelPath] = a
		case a.Storage == chatqueue.StorageBlob:
			blobs[a.RelPath] = a
		}
	}
	lead := "I've attached a file to this message. Its full path:"
	if len(files) > 1 {
		lead = fmt.Sprintf("I've attached %d files to this message. Their full paths:", len(files))
	}
	if len(blobs)+len(withheld) > 0 {
		lead = "I've attached a file to this message:"
		if len(files) > 1 {
			lead = fmt.Sprintf("I've attached %d files to this message:", len(files))
		}
	}
	lines := make([]string, 0, len(files))
	for _, f := range files {
		if a, ok := withheld[f]; ok {
			lines = append(lines, "- "+path.Base(a.RelPath)+" (not available to this run)")
			continue
		}
		if a, ok := blobs[f]; ok {
			lines = append(lines, blobAttachmentLine(a))
			continue
		}
		lines = append(lines, "- /output/"+agentSlug+"/"+f)
	}
	block := lead + "\n\n" + strings.Join(lines, "\n")
	if text != "" {
		block = text + "\n\n" + block
	}
	return block + rest
}

// A Document request can carry a plain workbook. Add its guidance after
// selecting the admitted prompt so the Document instructions cannot erase it.
func attachmentTurnPrompt(message, content string, opt ws.ChatMessageOption, stored []chatqueue.StoredAttachment) string {
	switch {
	case opt.DocumentCreationIntent != nil:
		message = documentCreationRunPrompt(content, opt.DocumentCreationIntent)
	case opt.DocumentIterationIntent != nil:
		message = documentIterationRunPrompt(content, opt.DocumentIterationIntent)
	}
	return message + workbookAttachmentHint(stored)
}

// Only a readable file on this turn warrants a reminder about live edits.
func workbookAttachmentHint(stored []chatqueue.StoredAttachment) string {
	for _, a := range stored {
		if a.Withheld {
			continue
		}
		switch strings.ToLower(path.Ext(a.RelPath)) {
		case ".xlsx", ".xlsm":
			return "\n\nAn Excel attachment alone grants no live Sheet edits. Before promising a change, verify write access with craft_documents and check the exact tool name with craft_tools."
		}
	}
	return ""
}

// blobAttachmentLine names a blob-stored attachment for the agent: the file's
// name, its id and size, and the command that saves the whole file into the
// run's own HOME (deleted when the run ends, so the copy does not join the
// crew's shared tree). Printing with `read` is offered only for text: a
// binary file over the read budget is refused there, and a prefix of a
// workbook or PDF opens as nothing.
func blobAttachmentLine(a chatqueue.StoredAttachment) string {
	name := path.Base(a.RelPath)
	size := ""
	if a.Size > 0 {
		size = fmt.Sprintf(", %d bytes", a.Size)
	}
	return fmt.Sprintf("- %s (attachment id %s%s; not in your working directory. Save the whole file with: crewship agent attachment save %s ~/%s — for short text you can print it with: crewship agent attachment read %s)",
		name, a.ID, size, a.ID, shellSafeFileName(name, a.ID), a.ID)
}

// shellSafeFileName is a file name the agent can paste into a shell command
// unquoted: letters, digits, dot, dash and underscore, anything else an
// underscore. A name with nothing usable left falls back to the id.
func shellSafeFileName(name, id string) string {
	b := []byte(name)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			b[i] = '_'
		}
	}
	out := strings.TrimLeft(string(b), ".")
	if strings.Trim(out, "_") == "" {
		return id
	}
	return out
}

// Lead-ins written by lib/attachment-message.ts (composeMessageWithAttachments).
const (
	attachmentOneLead     = "I've attached a file to this message. The path is relative to your working directory:"
	attachmentManyPrefix  = "I've attached "
	attachmentManySuffix  = " files to this message. The paths are relative to your working directory:"
	maxAttachmentsPerTurn = 100
)

// splitAttachmentBlock is the Go twin of splitAttachmentBlock in
// lib/attachment-message.ts: only the exact block that module writes, at the
// end of the message, with the count it states and paths under
// attachments/, is taken apart. Anything else yields no files.
func splitAttachmentBlock(content string) (string, []string) {
	at := strings.LastIndex(content, "I've attached ")
	if at < 0 || (at > 0 && (at < 2 || content[at-2:at] != "\n\n")) {
		return content, nil
	}
	lines := strings.Split(content[at:], "\n")
	if len(lines) < 3 || lines[1] != "" {
		return content, nil
	}
	lead, entries := lines[0], lines[2:]
	count := 0
	switch {
	case lead == attachmentOneLead:
		count = 1
	case strings.HasPrefix(lead, attachmentManyPrefix) && strings.HasSuffix(lead, attachmentManySuffix):
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(lead, attachmentManyPrefix), attachmentManySuffix))
		if err != nil || n < 2 {
			return content, nil
		}
		count = n
	default:
		return content, nil
	}
	if count != len(entries) || count > maxAttachmentsPerTurn {
		return content, nil
	}
	files := make([]string, 0, count)
	for _, line := range entries {
		p, ok := strings.CutPrefix(line, "- ")
		if !ok || !strings.HasPrefix(p, "attachments/") || strings.Contains(p, "..") || path.Base(p) == "" {
			return content, nil
		}
		files = append(files, p)
	}
	text := ""
	if at >= 2 {
		text = content[:at-2]
	}
	return text, files
}
