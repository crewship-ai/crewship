package ws

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/askforms"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/costvis"

	"golang.org/x/net/websocket"
)

// Client represents a single authenticated WebSocket connection with its
// channel subscriptions and outbound message buffer. authSessionID is
// the user_sessions row that authorized this connection (empty for
// CLI-token-derived tickets); the hub's shared revocation sweep
// (Hub.sweepRevokedSessions) groups clients by this field to detect
// server-side logout and force-close with the session_revoked frame.
//
// consecutiveDrops + disconnectFired implement the slow-consumer
// disconnect logic in Hub.dispatch. The hub-level recordDrop accounts
// the global counter and logs every 16 drops, but a single stuck
// client would otherwise stay subscribed indefinitely, accumulating
// wasted dispatch work on every broadcast. consecutiveDrops resets on
// the next successful send so transient hiccups don't trip the cutoff;
// disconnectFired is a one-shot guard so the burst of drops that
// follows the threshold doesn't spawn multiple teardown goroutines.
type Client struct {
	conn             *websocket.Conn
	hub              *Hub
	userID           string
	authSessionID    string
	channels         map[string]bool
	send             chan []byte
	ctx              context.Context
	cancel           context.CancelFunc
	mu               sync.Mutex   // protects channels map
	sendMu           sync.RWMutex // serializes senders with queue closure
	sendClosed       bool
	consecutiveDrops atomic.Uint32
	disconnectFired  atomic.Bool
	// cancelWaiters holds this socket's pending cancel confirmations, one
	// waiter per registered run. Requests for the same run share it.
	cancelWaitMu  sync.Mutex
	cancelWaiters map[*cancelCompletion]*cancelWaiter
	// writeWait overrides defaultWriteWait per connection; zero means use
	// the default. Set at construction in the hub; only tests vary it.
	writeWait time.Duration
}

func (c *Client) readPump() {
	defer func() {
		c.cancel()
		c.hub.unregister <- c
		c.conn.Close()
	}()

	for {
		var raw []byte
		if err := websocket.Message.Receive(c.conn, &raw); err != nil {
			break
		}

		if !auth.StreamCredentialCurrent(c.ctx) {
			return
		}

		var msg ClientMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			// A frame we can't even parse is an operator-visible symptom (a
			// broken/skewed client), not a silent no-op — WARN it with remote +
			// agent context and hand the client a legible error frame instead of
			// dropping the frame on the floor with no signal on either side (#1386).
			//
			// Channel is empty and stays empty: nothing about an unparseable
			// frame says which conversation it concerned, so this error belongs
			// to the CONNECTION, not to a chat. Readers that key on the channel
			// (the browser's chat surface) ignore it for that reason; readers of
			// the connection itself (the CLI's CloseReason) still get the text.
			c.hub.logger.Warn("malformed message frame",
				"user_id", c.userID, "remote_addr", c.remoteAddr(), "error", err)
			c.sendError("", "malformed message frame")
			continue
		}

		switch msg.Type {
		case "subscribe":
			c.subscribe(msg.Channel)
		case "unsubscribe":
			c.unsubscribe(msg.Channel)
		case "ping":
			c.safeSend(c.hub.pong())
		case "send_message":
			c.hub.logger.Debug("message received", "user_id", c.userID, "channel", msg.Channel)
			c.handleSendMessage(msg)
		case "cancel_message":
			c.hub.logger.Debug("cancel requested", "user_id", c.userID)
			c.handleCancelMessage(msg)
		case "resume":
			c.handleResume(msg)
		case QueueListMessageType, QueueRemoveMessageType, QueueSendNowMessageType:
			// Chat v5 B4 queue verbs (chat_queue.go).
			c.handleQueueMessage(msg)
		default:
			// An unrecognized type is the version-skew symptom #1386 named: a
			// newer/older client speaking a verb this server doesn't route. Log it
			// WARN (with the type + remote + agent context) and tell the client so
			// the mismatch is visible on both sides rather than silently ignored.
			// Echoes whatever channel the frame carried, which is usually none —
			// an unroutable verb is a connection-level fault like the malformed
			// frame above, not a statement about any one chat.
			c.hub.logger.Warn("unknown message type",
				"type", msg.Type, "user_id", c.userID, "remote_addr", c.remoteAddr())
			c.sendError(msg.Channel, "unknown message type: "+msg.Type)
		}
	}
}

// remoteAddr returns this connection's remote address for log context,
// best-effort: the server-side websocket.Conn carries the originating
// *http.Request, but a Client constructed without a real socket (tests that
// only drain the send channel) has neither, so both nil cases return "".
func (c *Client) remoteAddr() string {
	if c.conn == nil {
		return ""
	}
	if req := c.conn.Request(); req != nil {
		return req.RemoteAddr
	}
	return ""
}

// defaultWriteWait bounds how long a single outbound frame may block in
// conn.Write before the connection is torn down. Without it, a client
// that has stopped reading (full TCP receive window) blocks the write
// indefinitely — the goroutine hangs until the kernel-level TCP timeout
// (minutes), holding a slot and stalling broadcast dispatch behind it.
// The hub-level slow-consumer drop logic (consecutiveDropsBeforeDisconnect)
// only fires when the per-client send buffer overflows; it does not help
// once a write has already entered a blocking syscall.
const defaultWriteWait = 10 * time.Second

// SheetConsentStaleReason identifies the recoverable Sheet admission refusal.
const SheetConsentStaleReason = "consent_stale"

func (c *Client) writePump() {
	var missedChecks int
	ticker := time.NewTicker(30 * time.Second)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case <-c.ctx.Done():
			return
		case msg, ok := <-c.send:
			if !ok {
				return
			}
			if !c.writeFrame(msg) {
				return
			}
		case <-ticker.C:
			if !c.writeCheckedFrame(pingMessageBytes, &missedChecks) {
				return
			}
		}
	}
}

// writeFrame writes one frame under a fresh write deadline and reports
// whether the caller should keep the pump running. A failed or timed-out
// write returns false so writePump exits and the deferred Close runs.
func (c *Client) writeFrame(msg []byte) bool {
	return c.writeCheckedFrame(msg, nil)
}

// Only the ticker supplies a counter. A stalled membership lookup can cost
// a heartbeat during a long build. Never send an unchecked frame, and close
// on the third consecutive missed check or immediately on a definitive denial.
func (c *Client) writeCheckedFrame(msg []byte, missedChecks *int) bool {
	var authorizer ChannelAuthorizer
	if c.hub != nil {
		authorizer = c.hub.channelAuth
	}
	if gate, ok := authorizer.(interface {
		CanDeliver(context.Context, string, string) (bool, error)
	}); ok {
		var envelope struct {
			Channel string `json:"channel"`
		}
		if json.Unmarshal(msg, &envelope) != nil {
			return false
		}
		ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
		allowed, err := gate.CanDeliver(ctx, c.userID, envelope.Channel)
		cancel()
		if missedChecks != nil && envelope.Channel == "" {
			if transientHeartbeatCheck(err) && c.ctx.Err() == nil {
				(*missedChecks)++
				return *missedChecks < 3
			}
			*missedChecks = 0
		}
		if err != nil || !allowed {
			if page, ok := strings.CutPrefix(envelope.Channel, "page:"); ok && c.hub.isWorkbookPage(page) {
				// Drop protected frames already queued before revocation. The separate
				// channel-less session_closed control must still pass this shared socket.
				return true
			}
			return false
		}
	}
	msg, ok := c.costVisibleFrame(authorizer, msg)
	if !ok {
		return true // frame dropped, connection kept
	}
	wait := c.writeWait
	if wait <= 0 {
		wait = defaultWriteWait
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(wait)); err != nil {
		return false
	}
	if !auth.StreamCredentialCurrent(c.ctx) {
		return false
	}
	if _, err := c.conn.Write(msg); err != nil {
		return false
	}
	return true
}

func transientHeartbeatCheck(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// SQLite extended result codes retain SQLITE_BUSY and SQLITE_LOCKED in the low byte.
	var coded interface{ Code() int }
	return errors.As(err, &coded) && (coded.Code()&255 == 5 || coded.Code()&255 == 6)
}

// costReader is the optional authorizer half of the #3590 money rule.
type costReader interface {
	CanReadCosts(ctx context.Context, userID, channel string) (bool, error)
}

// costVisibleFrame removes money amounts (internal/costvis) from a frame bound
// for a user who is not OWNER/ADMIN of the channel's workspace. Journal
// entries, routine step/run events and chat run metadata all carry them.
// It reports false when the frame could not be redacted; the caller drops it
// rather than send amounts. Without any authorizer (unit-test hubs) frames
// pass unchanged, matching CanDeliver above.
func (c *Client) costVisibleFrame(authorizer ChannelAuthorizer, msg []byte) ([]byte, bool) {
	if authorizer == nil || !costvis.MayCarry(msg) {
		return msg, true
	}
	if cr, ok := authorizer.(costReader); ok {
		var envelope struct {
			Channel string `json:"channel"`
		}
		_ = json.Unmarshal(msg, &envelope)
		ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
		allowed, err := cr.CanReadCosts(ctx, c.userID, envelope.Channel)
		cancel()
		if err == nil && allowed {
			return msg, true
		}
	}
	out, err := costvis.RedactJSON(msg)
	if err != nil {
		return nil, false
	}
	return out, true
}

// Session revocation is enforced by the hub's shared sweep
// (Hub.sweepRevokedSessions in hub.go), not a per-connection watcher —
// see that function's doc comment for why (#1255 item 3).

// sendError marshals the standard error frame and queues it on this client's
// send buffer. The payload carries the reason under BOTH "message" and "error":
// "message" is the key the reject-path frames (hub.go sendWSAuthFrame) and the
// CLI's CloseReason reader use, so a post-auth run-path error is now legible to
// the same reader that already surfaces auth rejections (#1386); "error" is kept
// for back-compat with existing consumers (e.g. the dashboard) that key on it.
func (c *Client) sendError(channel, msg string) {
	c.safeSend(errorFrame(channel, msg))
}

// sendRefusedError is sendError for one refused send_message. It names the send
// by the client_message_id it carried, so a client with several unconfirmed
// messages gives back the refused one and no other. SendRefusedCode tells it from
// the other errors of the same channel, such as a denied subscription. Older
// clients ignore both.
func (c *Client) sendRefusedError(channel, msg, clientMessageID string) {
	payload := map[string]string{"message": msg, "error": msg, "code": SendRefusedCode}
	if clientMessageID != "" {
		payload["client_message_id"] = clientMessageID
	}
	resp, _ := json.Marshal(ServerMessage{Type: "error", Channel: channel, Payload: payload})
	c.safeSend(resp)
}

// trySendError is sendError with a non-blocking enqueue (trySend). Hub
// sweep/notify goroutines use it so one client's full send buffer can't
// stall the shared loop; the frame is best-effort there.
func (c *Client) trySendError(channel, msg string) {
	c.trySend(errorFrame(channel, msg))
}

// errorFrame builds the unified error frame shared by sendError/trySendError.
// See sendError for why the reason appears under both "message" and "error".
func errorFrame(channel, msg string) []byte {
	payload := map[string]string{"message": msg, "error": msg}
	resp, _ := json.Marshal(ServerMessage{
		Type:    "error",
		Channel: channel,
		Payload: payload,
	})
	return resp
}

// unwrapDoubleEncoded handles a double-encoded payload (the frontend sends a
// JSON.stringify'd string): when raw is a JSON string, the inner value is
// returned as the payload; anything else passes through unchanged.
func unwrapDoubleEncoded(raw json.RawMessage) json.RawMessage {
	if len(raw) > 0 && raw[0] == '"' {
		var unwrapped string
		if err := json.Unmarshal(raw, &unwrapped); err == nil {
			return json.RawMessage(unwrapped)
		}
	}
	return raw
}

func (c *Client) subscribe(channel string) {
	if channel == "" {
		return
	}

	// Validate channel access: deny by default when no authorizer is configured.
	if c.hub.channelAuth == nil {
		c.hub.logger.Warn("channel subscription denied: no authorizer configured", "user_id", c.userID, "channel", channel)
		c.sendError(channel, "access denied")
		return
	}
	// Grant path: an authorizer ERROR is treated exactly like a deny —
	// fail closed. Only the periodic sweep (which takes access away)
	// distinguishes the two.
	if ok, err := c.hub.channelAuth.CanSubscribe(c.ctx, c.userID, channel); err != nil || !ok {
		c.hub.logger.Warn("channel subscription denied", "user_id", c.userID, "channel", channel, "error", err)
		c.sendError(channel, "access denied")
		return
	}

	c.mu.Lock()
	c.channels[channel] = true
	c.mu.Unlock()

	c.hub.mu.Lock()
	if _, ok := c.hub.channels[channel]; !ok {
		c.hub.channels[channel] = make(map[*Client]bool)
	}
	c.hub.channels[channel][c] = true
	c.hub.mu.Unlock()

	c.hub.logger.Debug("client subscribed", "user_id", c.userID, "channel", channel)
}

func (c *Client) unsubscribe(channel string) {
	if channel == "" {
		return
	}
	c.mu.Lock()
	delete(c.channels, channel)
	c.mu.Unlock()

	c.hub.mu.Lock()
	if subs, ok := c.hub.channels[channel]; ok {
		delete(subs, c)
		if len(subs) == 0 {
			delete(c.hub.channels, channel)
		}
	}
	c.hub.mu.Unlock()
}

func (c *Client) safeSend(data []byte) (sent bool) {
	c.sendMu.RLock()
	defer c.sendMu.RUnlock()
	if c.sendClosed {
		return false
	}
	select {
	case c.send <- data:
		return true
	case <-c.ctx.Done():
		return false
	}
}

// trySend is the non-blocking variant of safeSend: enqueue if the buffer
// has room, otherwise drop the frame immediately. Used by hub-side
// goroutines (connection sweep, revocation notify) that must never park
// behind one client's saturated buffer. The shared lock synchronizes enqueue
// with unregister; recovering a send-on-closed panic would still be a race.
func (c *Client) trySend(data []byte) (sent bool) {
	c.sendMu.RLock()
	defer c.sendMu.RUnlock()
	if c.sendClosed {
		return false
	}
	select {
	case c.send <- data:
		return true
	default:
		return false
	}
}

// closeSend wakes any blocked safeSend before waiting for its read lock.
// The hub calls this after removing the client from its subscription maps.
func (c *Client) closeSend() {
	if c.cancel != nil {
		c.cancel()
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if !c.sendClosed {
		c.sendClosed = true
		close(c.send)
	}
}

// AgentBusyEventType is the chat-event name for a busy rejection (the chat
// already has a live agent run — ErrAgentBusy). Rendered by the frontend's
// agent_busy case, which reuses the error-bubble path and settles the
// sender's composer state; delivered sender-only, never broadcast.
//
// Exported because the CLI is the second client that has to recognise this
// frame: the busy branch below deliberately emits no terminal frame, so a
// client that does not know this name waits forever for a `done` that is
// never coming. `crewship run` and `crewship ask` did exactly that until
// #2416. Every Go reader — three CLI event loops and their tests — now
// names this constant rather than repeating the literal, so the string
// cannot drift out from under one of them without breaking the build.
//
// The frontend still carries its own copy (hooks/use-chat.ts, in the
// ChatEventType union and the switch that routes it to the error bubble);
// nothing ties the two languages together, so a rename here means editing
// that file too.
//
// The same frame answers a send refused because the server, not the agent,
// is full: metadata.code is then ServerCapacityCode. Keeping the frame type
// lets every existing client settle the send without a new case.
const AgentBusyEventType = "agent_busy"

// CrewProvisioningEventType is the chat event a send receives when it was
// parked behind an environment build. The server then sends done, and replays
// the message on the same session channel once the build finishes; that
// replay is the actual run. Metadata status "failed" means the build never
// started and nothing will replay.
const CrewProvisioningEventType = "crew_provisioning"

// agentBusyNotice is the user-facing text of the sender-only busy rejection.
const agentBusyNotice = "The agent is busy with another run right now. Please wait for it to finish."

// agentBusySavedNotice answers a send that was saved and marked not run.
const agentBusySavedNotice = "Your message is saved. The agent is busy with another run, so it did not run yet. Send it again once the agent is free."

// serverCapacityNotice is the sender-only refusal when the agent is free but
// the server or its crew has no run place left (ErrServerCapacity).
const serverCapacityNotice = "The server has no free place to run agents right now (its run limit is reached). Please try again in a moment."

// crewCapacityNotice and crewCapacitySavedNotice say the same of a full crew.
const (
	crewCapacityNotice      = "This crew already runs as many agents as it can at once. Wait until one of them finishes, or ask an admin to raise the crew's memory or agent limit."
	crewCapacitySavedNotice = "Your message is saved but did not run yet: this crew already runs as many agents as it can at once. Send it again when one of them finishes, or ask an admin to raise the crew's memory or agent limit."
)

// serverCapacitySavedNotice answers such a send that was saved and marked not run.
const serverCapacitySavedNotice = "Your message is saved. The server has no free place to run agents right now, so it did not run yet. Send it again in a moment."

type sendMessagePayload struct {
	ChatID  string `json:"session_id"`
	Content string `json:"content"`
	// ReceiptID correlates a browser Sheet send with its saved-message
	// event. It is local to the sending socket and carries no authority.
	ReceiptID string `json:"receipt_id,omitempty"`
	// MaxTurns caps the adapter agent loop for this run (`--max-turns` CLI
	// flag). 0/omitted leaves the adapter default in place. Clamped via
	// clampMaxTurns before use — this arrives from an untrusted client.
	MaxTurns int `json:"max_turns,omitempty"`
	// Metadata rides WITH the message instead of inside it: the ask-form
	// submission envelope (internal/askforms) is the only thing that uses it
	// today. Content is untouched by its presence, which is what keeps a form
	// submission an ordinary message to every CLI adapter.
	//
	// Untrusted, and deliberately not validated here — this is a transport
	// hop. The chat handler decides what, if anything, is worth persisting;
	// see chatbridge.HandleChatMessage.
	Metadata map[string]any `json:"metadata,omitempty"`
	// QueueIfBusy (Chat v5 B4): when the chat already has a live run, queue
	// this message to run after it and answer with a private message_queued
	// frame, instead of refusing it. Clients that omit it keep today's
	// behaviour.
	QueueIfBusy    bool `json:"queue_if_busy,omitempty"`
	DocumentChoice bool `json:"document_choice,omitempty"`
	// Chat v5 opt-ins (see ChatMessageOption). Omitted = today's behaviour.
	DeferOnMissingCredential bool `json:"defer_on_missing_credential,omitempty"`
	NativeAttachments        bool `json:"native_attachments,omitempty"`
	StreamReasoning          bool `json:"stream_reasoning,omitempty"`
	// ClientMessageID is the sender's stable id for this composed message,
	// reused on retry so a queued send is not queued twice. Untrusted:
	// validClientMessageID bounds it before it goes anywhere.
	ClientMessageID string `json:"client_message_id,omitempty"`
}

// maxClientMessageIDBytes matches chatqueue.MaxClientMessageIDBytes, the
// column the id is stored in.
const maxClientMessageIDBytes = 128

// validClientMessageID accepts an omitted id, or 1–128 bytes of ASCII letters,
// digits and . _ : - (UUIDs, ULIDs and prefixed ids all fit). Anything else
// is refused rather than trimmed, so a client never has its retry silently
// matched against a different id.
func validClientMessageID(id string) bool {
	if len(id) > maxClientMessageIDBytes {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
		case ch == '.' || ch == '_' || ch == ':' || ch == '-':
		default:
			return false
		}
	}
	return true
}

// maxAllowedTurns is the hard ceiling on a client-supplied turn cap. The whole
// point of --max-turns is to STOP a runaway from burning budget, so a WS client
// (CLI, browser devtools, anything) must not be able to disable that guard by
// sending a huge value — nor pass a negative one with undefined adapter meaning.
const maxAllowedTurns = 200

// clampMaxTurns sanitizes an untrusted turn cap: negative → 0 (unset, adapter
// default), and anything above the ceiling is capped.
func clampMaxTurns(n int) int {
	if n < 0 {
		return 0
	}
	if n > maxAllowedTurns {
		return maxAllowedTurns
	}
	return n
}

// stopRegisteredRun asks this user's run in the chat to stop. ok is false when
// there is none; taken is false when the stop could not be stored, and then the
// run goes on. done reports how the run ended.
func (c *Client) stopRegisteredRun(chatID string, originOnly bool) (done *cancelCompletion, ok, taken bool) {
	key := c.userID + ":" + chatID
	c.hub.cancelMu.Lock()
	cancel, ok := c.hub.cancelFns[key]
	done = c.hub.cancelDone[key]
	stop := c.hub.runStops[key]
	c.hub.cancelMu.Unlock()
	if !ok || originOnly && (done == nil || done.origin != c) {
		return nil, false, false
	}
	if stop != nil {
		if err := stop.Request(); err != nil {
			c.hub.logger.Warn("stop not taken", "session_id", chatID, "user_id", c.userID, "error", err)
			return done, true, false
		}
	}
	c.hub.logger.Info("cancelling run", "session_id", chatID, "user_id", c.userID)
	cancel()
	return done, true, true
}

// WaitingMessageStopper is a chat handler with saved messages that start by
// themselves later. StopWaiting keeps userID's own ones in chatID from starting
// and reports how: StopTookBack, StopPaused, or "" when there were none.
type WaitingMessageStopper interface {
	StopWaiting(ctx context.Context, userID, chatID string) (outcome string, err error)
}

// What a stop did when no run was there to stop (waiting_message of a
// cancel_result).
const (
	StopTookBack = "taken_back"
	StopPaused   = "paused"
)

func (c *Client) handleCancelMessage(msg ClientMessage) {
	var payload struct {
		ChatID     string `json:"session_id"`
		RequestID  string `json:"request_id"`
		OriginOnly bool   `json:"origin_only"`
	}
	raw := unwrapDoubleEncoded(msg.Payload)
	if err := json.Unmarshal(raw, &payload); err != nil || payload.ChatID == "" || len(payload.RequestID) > 128 {
		return
	}

	done, ok, taken := c.stopRegisteredRun(payload.ChatID, payload.OriginOnly)
	if !ok && !payload.OriginOnly && c.hub.deferredChatStopper != nil {
		// A message that waited for its crew's build starts no run any more.
		withdrew := c.hub.deferredChatStopper(c.userID, payload.ChatID)
		// One that stopped waiting after the first look is a run by now.
		done, ok, taken = c.stopRegisteredRun(payload.ChatID, false)
		if !ok && withdrew {
			if payload.RequestID != "" {
				c.sendStoppedWaiting(payload.ChatID, payload.RequestID, StopTookBack)
			}
			return
		}
	}
	if ok && !taken {
		if payload.RequestID != "" {
			c.sendCancelResult(payload.ChatID, payload.RequestID, false, CancelReasonNotTaken)
		}
		return
	}
	waiting, _ := c.hub.chatHandler.(WaitingMessageStopper)
	if !ok && !payload.OriginOnly && (c.hub.detachedChatStopper != nil || waiting != nil) {
		// No run of this process answers for the chat. A turn left behind by
		// a server restart still holds it; stopping it is the user's way out.
		// The probe and stop run off the read loop.
		go func() {
			ctx, cancelStop := context.WithTimeout(context.Background(), detachedChatStopTimeout)
			defer cancelStop()
			stopped, reason := false, ""
			if c.hub.detachedChatStopper != nil {
				stopped, reason = c.hub.detachedChatStopper(ctx, c.userID, payload.ChatID)
			}
			if !stopped && reason == "" && waiting != nil {
				// Nothing runs in the chat: what waits there must not start.
				outcome, err := waiting.StopWaiting(ctx, c.userID, payload.ChatID)
				if err != nil {
					c.hub.logger.Error("cannot take back waiting messages", "session_id", payload.ChatID, "user_id", c.userID, "error", err)
				}
				if outcome != "" {
					if payload.RequestID != "" {
						c.sendStoppedWaiting(payload.ChatID, payload.RequestID, outcome)
					}
					return
				}
				if err != nil {
					reason = CancelReasonNotTaken
				}
			}
			if payload.RequestID == "" {
				return
			}
			if !stopped && reason == "" {
				reason = cancelReasonNoActiveRun
				if c.hub.baseRunContext().Err() != nil {
					// The runs of a server going down leave its registry
					// before their agents have ended.
					reason = CancelReasonNotTaken
				}
			}
			c.sendCancelResult(payload.ChatID, payload.RequestID, stopped, reason)
		}()
		return
	}
	// Legacy clients do not request a confirmation. A confirmation is private
	// to its requesting socket and cannot be confused with another user's done.
	if payload.RequestID == "" {
		return
	}
	if !ok || done == nil {
		c.sendCancelResult(payload.ChatID, payload.RequestID, false, cancelReasonNoActiveRun)
		return
	}
	c.awaitCancelResult(done, payload.ChatID, payload.RequestID)
}

// detachedChatStopTimeout bounds stopping a turn a restart left behind.
const detachedChatStopTimeout = 15 * time.Second

// Reasons carried by a cancel_result that reports cancelled:false.
const (
	cancelReasonNoActiveRun     = "no_active_run"
	cancelReasonNotCancelled    = "run_ended_without_cancellation"
	cancelReasonDeadline        = "confirmation_deadline_exceeded"
	cancelReasonTooManyRequests = "too_many_pending_requests"
)

// Reasons a client can act on.
const (
	// CancelReasonRefused: the stop did not reach the agent, it goes on working.
	CancelReasonRefused = "stop_refused"
	// CancelReasonUnsupported: so it does, because stopping this agent is not
	// verified on the container runtime of this server.
	CancelReasonUnsupported = "stop_unsupported"
	// CancelReasonUnconfirmed: nobody can say whether the agent still works.
	CancelReasonUnconfirmed = "stop_unconfirmed"
	// CancelReasonNotAllowed: another person's run holds the chat, and this one
	// may not stop it. Nothing was asked of the agent.
	CancelReasonNotAllowed = "stop_not_allowed"
	// CancelReasonNotTaken: the server could not even store the stop, mostly
	// because it is going down. Nothing was stopped; ask again.
	CancelReasonNotTaken = "stop_not_taken"
	// CancelReasonCommandMayFinish comes with cancelled:true: the agent has
	// ended, a command it had started may still finish.
	CancelReasonCommandMayFinish = "command_may_finish"
	// CancelReasonEnded: the run had ended before the stop reached it.
	CancelReasonEnded = cancelReasonNotCancelled
)

// cancelResultDeadline bounds how long a socket waits for a run it asked to
// cancel. A handler that never returns must not pin the waiter (or leave the
// caller without an answer): past the deadline the request is answered
// cancelled:false. A var so tests can shorten it.
var cancelResultDeadline = 90 * time.Second

// maxPendingCancelRequests caps the request IDs one socket may have waiting.
const maxPendingCancelRequests = 32

type cancelWaiter struct {
	chatID     string
	requestIDs []string
}

// awaitCancelResult registers requestID against the run's completion. A
// second request for a run that already has a waiter on this socket joins it
// and receives the same outcome, never an early denial.
func (c *Client) awaitCancelResult(done *cancelCompletion, chatID, requestID string) {
	c.cancelWaitMu.Lock()
	pending := 0
	for _, w := range c.cancelWaiters {
		pending += len(w.requestIDs)
	}
	if pending >= maxPendingCancelRequests {
		c.cancelWaitMu.Unlock()
		c.sendCancelResult(chatID, requestID, false, cancelReasonTooManyRequests)
		return
	}
	if c.cancelWaiters == nil {
		c.cancelWaiters = make(map[*cancelCompletion]*cancelWaiter)
	}
	if w, exists := c.cancelWaiters[done]; exists {
		w.requestIDs = append(w.requestIDs, requestID)
		c.cancelWaitMu.Unlock()
		c.sendCancelAccepted(chatID, requestID)
		return
	}
	c.cancelWaiters[done] = &cancelWaiter{chatID: chatID, requestIDs: []string{requestID}}
	c.cancelWaitMu.Unlock()
	// The acknowledgement tells a client that this server will answer with a
	// cancel_result; a client that never sees one is talking to a server that
	// predates the protocol.
	c.sendCancelAccepted(chatID, requestID)
	go func() {
		timer := time.NewTimer(cancelResultDeadline)
		defer timer.Stop()
		var cancelled bool
		var reason string
		select {
		case <-done.done:
			cancelled, reason = done.cancelled, done.reason
		case <-timer.C:
			reason = cancelReasonDeadline
		case <-c.ctx.Done():
			c.takeCancelWaiter(done)
			return
		}
		w := c.takeCancelWaiter(done)
		if w == nil {
			return
		}
		for _, id := range w.requestIDs {
			c.sendCancelResult(w.chatID, id, cancelled, reason)
		}
	}()
}

func (c *Client) takeCancelWaiter(done *cancelCompletion) *cancelWaiter {
	c.cancelWaitMu.Lock()
	defer c.cancelWaitMu.Unlock()
	w := c.cancelWaiters[done]
	delete(c.cancelWaiters, done)
	return w
}

func (c *Client) sendCancelAccepted(chatID, requestID string) {
	data, _ := json.Marshal(ServerMessage{Type: "cancel_accepted", Payload: map[string]any{"session_id": chatID, "request_id": requestID}})
	c.safeSend(data)
}

func (c *Client) sendCancelResult(chatID, requestID string, cancelled bool, reason string) {
	payload := map[string]any{"session_id": chatID, "request_id": requestID, "cancelled": cancelled}
	if reason != "" {
		payload["reason"] = reason
	}
	data, _ := json.Marshal(ServerMessage{Type: "cancel_result", Payload: payload})
	c.safeSend(data)
}

// sendStoppedWaiting confirms a stop that found no run but kept the person's
// waiting messages from starting.
func (c *Client) sendStoppedWaiting(chatID, requestID, outcome string) {
	data, _ := json.Marshal(ServerMessage{Type: "cancel_result", Payload: map[string]any{
		"session_id": chatID, "request_id": requestID, "cancelled": true, "waiting_message": outcome}})
	c.safeSend(data)
}

type resumePayload struct {
	ChatID  string `json:"session_id"`
	LastSeq int64  `json:"last_seq"`
}

// handleResume replays the in-flight run's buffered frames to a client that
// (re)connected mid-generation, so it catches up on everything it missed. Replay
// is offered ONLY while a run is still active: a completed run is already
// persisted and served from chat history, so replaying it too would double it.
// A truncated buffer answers with "resume_reset" telling the client to reload
// history instead. Requires the same channel authorization as subscribe.
func (c *Client) handleResume(msg ClientMessage) {
	var payload resumePayload
	raw := unwrapDoubleEncoded(msg.Payload)
	if err := json.Unmarshal(raw, &payload); err != nil || payload.ChatID == "" {
		return
	}

	channel := "session:" + payload.ChatID
	// Deny by default: same authorization gate as subscribe so a client can't
	// replay another workspace's/session's stream by guessing a chat id.
	// Authorizer errors fail closed, like every grant path.
	if c.hub.channelAuth == nil {
		c.hub.logger.Warn("resume denied", "user_id", c.userID, "channel", channel)
		return
	}
	if ok, err := c.hub.channelAuth.CanSubscribe(c.ctx, c.userID, channel); err != nil || !ok {
		c.hub.logger.Warn("resume denied", "user_id", c.userID, "channel", channel, "error", err)
		return
	}

	// Every authorized resume ends with one run_state frame, including the
	// cases that replay nothing: a run that finished between the client's
	// history read and this resume is otherwise invisible to it (run_state.go).
	defer c.sendRunState(payload.ChatID)

	res := c.hub.streams.replay(channel, payload.LastSeq)
	if !res.found || !res.active {
		// No in-flight run (or it already finished + persisted) — history covers
		// it; nothing to replay.
		return
	}
	if res.reset {
		// Buffer overflowed and can't serve a coherent replay — tell the client
		// to reload history.
		if data, err := json.Marshal(ServerMessage{Type: "resume_reset", Channel: channel}); err == nil {
			c.safeSend(data)
		}
		return
	}
	for _, frame := range res.frames {
		c.safeSend(frame)
	}
}

func (c *Client) handleSendMessage(msg ClientMessage) {
	receivedAt := time.Now()
	c.hub.logger.Debug("handleSendMessage", "user_id", c.userID, "payload_len", len(msg.Payload))

	var payload sendMessagePayload
	// Handle double-encoded payload (frontend sends JSON.stringify'd string)
	raw := unwrapDoubleEncoded(msg.Payload)
	if err := json.Unmarshal(raw, &payload); err != nil {
		// A send_message the server can't decode never starts a run (no run row,
		// no log) — the exact silent-failure shape #1386 chases. WARN it (with
		// agent + remote context) and return the reason to the client.
		c.hub.logger.Warn("invalid send_message payload",
			"user_id", c.userID, "remote_addr", c.remoteAddr(), "error", err, "payload_len", len(msg.Payload))
		c.sendError(msg.Channel, "invalid payload")
		return
	}

	// Every refusal below is ABOUT a specific chat, so address it to that chat's
	// channel — taken from the decoded payload rather than from msg.Channel,
	// which a client is not obliged to set on a send_message (the CLI does not).
	// An error frame naming no channel belongs to no conversation and a chat
	// surface cannot safely attribute it: hooks/use-chat.ts drops unaddressed
	// error frames rather than render them against whichever chat is open. The
	// decode failure above is the one case with nothing to name — the payload
	// that would have carried the chat id is the thing that did not parse.
	errCh := msg.Channel
	if payload.ChatID != "" {
		errCh = "session:" + payload.ChatID
	}

	// Named in every refusal. An id that is not valid is not echoed.
	refusedID := payload.ClientMessageID
	if !validClientMessageID(refusedID) {
		refusedID = ""
	}

	submissionID := askSubmissionID(payload.Metadata)
	var documentReply sync.Once
	var acceptDocument func()
	var refuseDocument func()
	if payload.DocumentChoice {
		if payload.ReceiptID == "" || len(payload.ReceiptID) > 64 || !validClientMessageID(payload.ReceiptID) ||
			(payload.Metadata["open_document"] == nil && payload.Metadata["artifact_refs"] == nil) || submissionID != "" {
			c.sendRefusedError(errCh, "invalid document receipt", refusedID)
			return
		}
		// A queue item cannot carry this choice. Even when the sender has not
		// seen the busy state yet, keep both the text and the choice locally.
		payload.QueueIfBusy = false
		payload.DeferOnMissingCredential = false
		reply := func(kind string) {
			documentReply.Do(func() {
				data, _ := json.Marshal(ServerMessage{Type: kind, Channel: errCh, Payload: map[string]string{"receipt_id": payload.ReceiptID}})
				c.safeSend(data)
			})
		}
		acceptDocument = func() { reply("sheet_send_accepted") }
		refuseDocument = func() { reply("document_send_refused") }
	}
	sendRefusal := func(channel, message string) {
		if refuseDocument != nil {
			refuseDocument()
			return
		}
		if submissionID != "" {
			c.sendAskSubmissionError(channel, submissionID, message, nil)
		} else {
			c.sendRefusedError(channel, message, refusedID)
		}
	}

	if c.hub.chatHandler == nil {
		sendRefusal(errCh, "chat not available")
		return
	}

	if payload.ChatID == "" || payload.Content == "" {
		c.hub.logger.Warn("send_message missing fields",
			"user_id", c.userID, "remote_addr", c.remoteAddr(),
			"chat_id_empty", payload.ChatID == "", "content_empty", payload.Content == "")
		sendRefusal(errCh, "session_id and content required")
		return
	}

	if !validClientMessageID(payload.ClientMessageID) {
		c.hub.logger.Warn("send_message invalid client_message_id",
			"user_id", c.userID, "remote_addr", c.remoteAddr(), "chat_id", payload.ChatID, "id_len", len(payload.ClientMessageID))
		sendRefusal(errCh, "invalid client_message_id")
		return
	}

	// Validate session access: user must be authorized for this chat's channel
	if c.hub.channelAuth != nil {
		// Grant path — authorizer errors fail closed.
		if ok, err := c.hub.canAct(c.ctx, c.userID, payload.ChatID); err != nil || !ok {
			c.hub.logger.Warn("send_message denied: no access to session", "user_id", c.userID, "chat_id", payload.ChatID, "error", err)
			sendRefusal(errCh, "access denied")
			return
		}
	}

	// Copy provenance before detaching the run from the socket lifetime. The
	// client JSON decoder never populates this server-owned option.
	var originalCredential auth.OriginalCredential
	if source := auth.OriginalCredentialFromContext(c.ctx); source != nil {
		originalCredential = *source
	}
	go func() {
		channel := "session:" + payload.ChatID

		if refuseDocument != nil {
			defer refuseDocument()
		}
		// Safe retry: a send that repeats an accepted client_message_id is
		// answered with the original outcome and starts nothing. The id is
		// claimed before the queue check and the per-person guard below, so
		// of two concurrent copies exactly one goes on.
		reservation, releaseReservation, duplicate, reserveErr := c.hub.reserveSend(c.hub.baseRunContext(), c.userID, payload.ChatID, payload.ClientMessageID)
		defer releaseReservation()
		if duplicate != nil {
			documentReply.Do(func() { c.sendAlreadyAccepted(channel, payload.ChatID, payload.ReceiptID, duplicate) })
			return
		}
		if reserveErr != nil {
			c.hub.logger.Info("send refused: client message id not reserved", "session_id", payload.ChatID, "user_id", c.userID, "error", reserveErr)
			if errors.Is(reserveErr, ErrSendInProgress) {
				sendRefusal(channel, "This message is still being sent. Send it again in a moment.")
			} else {
				sendRefusal(channel, "Your message could not be sent. Try again.")
			}
			return
		}

		// Derive the run context from the HUB's server-lifetime context, NOT the
		// client socket (c.ctx). A client disconnect (navigating away, refresh,
		// network blip) must not cancel an in-flight generation — the run has to
		// finish and persist server-side so the reply is never lost. Explicit
		// Stop still cancels this run via cancelFns (handleCancelMessage).
		runCtx, runStop := NewRunStop(c.hub.baseRunContext())
		runCancel := func() { runStop.cancel(ErrExplicitStopRequested) }
		defer runStop.End()

		// Chat v5 B4: a queue_if_busy send during a live run is queued, not
		// refused. Returns false (ordinary path below) when nothing is running.
		if c.queueIfBusy(runCtx, channel, payload, ChatMessageOption{
			OriginalCredential: originalCredential,
			MaxTurns:           clampMaxTurns(payload.MaxTurns),
			Metadata:           payload.Metadata,
			QueueIfBusy:        true,
			ClientMessageID:    payload.ClientMessageID,
			SendReservation:    reservation,
		}, func(message string) { sendRefusal(channel, message) }) {
			return
		}

		// Reject if a run is already in progress for this user+session
		cancelKey := c.userID + ":" + payload.ChatID
		c.hub.cancelMu.Lock()
		if _, exists := c.hub.cancelFns[cancelKey]; exists {
			c.hub.cancelMu.Unlock()
			sendRefusal(channel, "a message is already being processed")
			return
		}
		runDone := &cancelCompletion{done: make(chan struct{}), origin: c}
		c.hub.cancelFns[cancelKey] = runCancel
		c.hub.cancelDone[cancelKey] = runDone
		c.hub.runStops[cancelKey] = runStop
		c.hub.cancelMu.Unlock()
		defer func() {
			c.hub.cancelMu.Lock()
			delete(c.hub.cancelFns, cancelKey)
			delete(c.hub.cancelDone, cancelKey)
			delete(c.hub.runStops, cancelKey)
			close(runDone.done)
			c.hub.cancelMu.Unlock()
		}()

		// Start (reset) this session's replay buffer for the run, emit the
		// run's `run_begin` frame, and mark it ended once the run returns — a
		// client that reconnects mid-run replays the buffered gap via the
		// "resume" message.
		//
		// This is the SAME recorder every server-initiated run uses (#1823, see
		// session_run.go). The socket sender is passed as the run's origin
		// because it may not be subscribed to the channel it just sent on and
		// must be served directly; everything else about the lifecycle —
		// sequencing, buffering, fan-out, the run_begin baseline — is shared,
		// so the WebSocket turn and a routine's turn cannot drift apart.
		//
		// The recording deliberately spans MORE than the RunAgent call: the
		// container-start status events and the terminal error/done pair below
		// are part of this turn and must be seq'd and replayable too. That is
		// why the bridge suppresses the orchestrator-level recording for this
		// path (AgentRunRequest.SuppressSessionStream) instead of the other way
		// round.
		// A rejected replay must not reset the original replay buffer or
		// announce a new run. Start recording only when the handler actually
		// emits an event; every admitted event still follows run_begin.
		var run SessionRun
		var streamStart sync.Once
		defer func() {
			if run != nil {
				run.End()
			}
		}()

		// Track whether the handler already told the user what went wrong.
		//
		// Every error path inside HandleChatMessage streams its own, specific
		// error event AND returns a non-nil error. The generic frame below was
		// emitted unconditionally on that non-nil return, so a well-classified
		// message ("The agent container failed to start (provisioning error)")
		// was always followed by a second, contentless red box reading "an
		// error occurred processing your message". Users saw two failures and
		// the informative one looked like the less authoritative of the pair.
		//
		// Recording it here rather than changing ten return sites keeps the
		// handler's contract intact: it may stream, or not, and the fallback
		// fires only when nothing was said.
		var streamedError bool
		var messageSaved atomic.Bool
		var askStateMu sync.Mutex
		askAccepted := false
		askError := ""
		var sheetReceipt sync.Once
		var sheetConsentRefused bool
		streamFn := func(ev ChatEvent) {
			if ev.Type == "error" && run == nil && payload.Metadata["artifact_refs"] != nil && payload.Metadata["resend_of"] == nil {
				if metadata, _ := ev.Metadata.(map[string]any); metadata["reason"] == SheetConsentStaleReason && metadata["message_id"] == nil {
					// This pre-admission refusal belongs to the sender and must
					// neither begin a run nor enter the session replay buffer.
					sheetConsentRefused = true
					if len(payload.ReceiptID) > 0 && len(payload.ReceiptID) <= 64 {
						ev.Metadata = map[string]any{"reason": SheetConsentStaleReason, "receipt_id": payload.ReceiptID}
					}
					data, _ := json.Marshal(ServerMessage{Type: "chat_event", Channel: channel, Payload: ev})
					// The writer drains the queue under its write deadline. A
					// disconnect cancels the wait instead of dropping this reply.
					c.safeSend(data)
					return
				}
			}
			if ev.Type == "user_message" && len(payload.ReceiptID) > 0 && len(payload.ReceiptID) <= 64 && (payload.Metadata["artifact_refs"] != nil || acceptDocument != nil) {
				metadata, _ := ev.Metadata.(map[string]any)
				if messageID, _ := metadata["message_id"].(string); messageID != "" && metadata["author_user_id"] == c.userID {
					if acceptDocument != nil {
						acceptDocument()
					} else {
						sheetReceipt.Do(func() {
							data, _ := json.Marshal(ServerMessage{Type: "sheet_send_accepted", Channel: channel, Payload: map[string]string{"receipt_id": payload.ReceiptID}})
							c.safeSend(data)
						})
					}
				}
			}
			if ev.Type == "user_message" {
				messageSaved.Store(true)
			} else if ev.Type == "error" && !messageSaved.Load() {
				ev.Metadata = withClientMessageID(ev.Metadata, refusedID)
			}
			if submissionID != "" {
				askStateMu.Lock()
				if ev.Type == "user_message" {
					if metadata, ok := ev.Metadata.(map[string]any); ok && metadata["ask_submission_id"] == submissionID {
						askAccepted = true
					}
				}
				if ev.Type == "error" && !askAccepted {
					askError = ev.Content
					askStateMu.Unlock()
					return // a refused send is private, never a shared run error
				}
				askStateMu.Unlock()
			}
			streamStart.Do(func() { run = c.hub.beginSessionRun(payload.ChatID, c) })
			if ev.ReportsFailure() {
				streamedError = true
			}
			run.Emit(ev)
		}

		err := c.hub.chatHandler.HandleChatMessage(
			runCtx,
			c.userID,
			payload.ChatID,
			payload.Content,
			streamFn,
			ChatMessageOption{
				ReceivedAt:               receivedAt,
				OriginalCredential:       originalCredential,
				MaxTurns:                 clampMaxTurns(payload.MaxTurns),
				Metadata:                 payload.Metadata,
				QueueIfBusy:              payload.QueueIfBusy,
				AcceptDocument:           acceptDocument,
				DeferOnMissingCredential: payload.DeferOnMissingCredential,
				NativeAttachments:        payload.NativeAttachments,
				StreamReasoning:          payload.StreamReasoning,
				ClientMessageID:          payload.ClientMessageID,
				SendReservation:          reservation,
			},
		)
		runDone.settle(err)
		if sheetConsentRefused && run == nil {
			return
		}
		if err != nil {
			var submissionError *askforms.SubmissionError
			if errors.As(err, &submissionError) {
				// Validation is a private send rejection, not a run event.
				// Do not start/reset replay or broadcast errors to other users.
				c.sendAskSubmissionError(channel, submissionError.SubmissionID, submissionError.Error(), submissionError.Errors)
				return
			}
			askStateMu.Lock()
			persisted, privateError := askAccepted, askError
			askStateMu.Unlock()
			if submissionID != "" && !persisted && !errors.Is(err, ErrCrewProvisioning) {
				if privateError == "" {
					privateError = "The form could not be sent. Your answers have not been saved."
				}
				if errors.Is(err, ErrCrewCapacity) {
					privateError = crewCapacityNotice
				} else if errors.Is(err, ErrServerCapacity) {
					privateError = serverCapacityNotice
				} else if errors.Is(err, ErrAgentBusy) {
					privateError = agentBusyNotice
				}
				c.sendAskSubmissionError(channel, submissionID, privateError, nil)
				// Only finish a stream this send actually began; a busy or
				// validation rejection must not reset another user's replay.
				if run != nil {
					streamFn(ChatEvent{Type: "done"})
				}
				return
			}
			if StreamAlreadyEnded(err) {
				return
			}
			// Don't emit error if context was cancelled (user requested stop)
			if runCtx.Err() == context.Canceled || EndedByStop(err) {
				streamFn(ChatEvent{Type: "done", Content: ""})
				return
			}
			// Busy rejection (cross-user run exclusivity): the chat already has
			// a live run, the bounced message was NOT persisted, and nothing may
			// touch the shared session channel. Reply to the rejected sender
			// alone via safeSend — the same sender-only mechanism the cancelKey
			// guard above uses — with no seq (not part of the resumable stream)
			// and NO terminal done: emitting agent_busy/done through streamFn
			// would broadcast to every subscriber, and the winning user's client
			// would finalize its live streaming turn and unlock its composer
			// mid-generation. The frontend's agent_busy handler settles the
			// sender's own composer state without needing a done.
			// Another sender's run claimed the chat between the queue check
			// above and the handler's own claim: the handler queued it.
			var queued *MessageQueued
			if errors.As(err, &queued) {
				c.sendMessageQueued(channel, payload.ChatID, payload.ReceiptID, queued)
				return
			}
			var accepted *MessageAlreadyAccepted
			if errors.As(err, &accepted) {
				documentReply.Do(func() { c.sendAlreadyAccepted(channel, payload.ChatID, payload.ReceiptID, accepted) })
				return
			}
			if errors.Is(err, ErrAgentBusy) {
				if refuseDocument != nil {
					refuseDocument()
					return
				}
				c.hub.logger.Info("send rejected: agent busy",
					"session_id", payload.ChatID, "user_id", c.userID)
				meta := map[string]any{"chat_id": payload.ChatID}
				notice, savedNotice := agentBusyNotice, agentBusySavedNotice
				if errors.Is(err, ErrServerCapacity) {
					// Same frame, so every client settles the send; the code
					// tells the person the server, not the agent, is full.
					meta["code"] = ServerCapacityCode
					notice, savedNotice = serverCapacityNotice, serverCapacitySavedNotice
					if errors.Is(err, ErrCrewCapacity) {
						meta[CapacityScopeKey] = CapacityScopeCrew
						notice, savedNotice = crewCapacityNotice, crewCapacitySavedNotice
					}
				}
				var saved *MessageNotRun
				if errors.As(err, &saved) {
					// The message is saved as not run; the client offers "Send again" for it.
					meta["message_id"], meta["status"] = saved.MessageID, "not_run"
					notice = savedNotice
				}
				var held *HeldForReconciliation
				if errors.As(err, &held) && held.Notice != "" {
					// Waiting would not help: name what holds the agent.
					meta["code"], meta["work_id"] = HeldForReconciliationCode, held.WorkID
					notice = held.Notice
				}
				if refusedID != "" {
					meta["client_message_id"] = refusedID
				}
				busy, merr := json.Marshal(ServerMessage{
					Type:    "chat_event",
					Channel: channel,
					Payload: ChatEvent{
						Type:     AgentBusyEventType,
						Content:  notice,
						Metadata: meta,
					},
				})
				if merr == nil {
					c.safeSend(busy)
				}
				return
			}
			// Crew auto-provisioning kicked off (chatbridge's needsProvision
			// branch): an EXPECTED first-run/rebuild state, not a failure.
			// HandleChatMessage already streamed a "crew_provisioning" event
			// on the shared channel — a build card telling the user what's
			// happening and to resend once it finishes — and returned this
			// sentinel purely as control flow, to stop itself from persisting
			// the message and running the agent against a container that
			// doesn't exist yet.
			//
			// Governing rule (see ErrCrewProvisioning's doc comment): an
			// expected state must not be reported as a failure, and a
			// control-flow sentinel must not reach a user as an error string.
			// Before this branch existed, every provisioning-triggered send
			// fell through to the generic path below: logged at ERROR (an
			// operator paging on ordinary first-run builds) and followed by a
			// second, contentless "an error occurred processing your message"
			// bubble stacked under the informative build card — the two
			// symptoms this branch prevents. A genuine enqueue failure (the
			// build never started) does NOT wrap this sentinel and still
			// falls through to the ERROR path below, unchanged.
			if errors.Is(err, ErrWaitsForPlace) {
				streamFn(ChatEvent{Type: "done", Content: ""})
				return
			}
			if errors.Is(err, ErrCrewProvisioning) {
				c.hub.logger.Info("message deferred: crew provisioning in progress",
					"session_id", payload.ChatID, "user_id", c.userID)
				streamFn(ChatEvent{Type: "done", Content: ""})
				return
			}
			// A retained creation submission is a rejected new send, not a
			// terminal event for the original model run. Reply only to this
			// sender; do not broadcast a synthetic done or user turn.
			var refused interface{ DocumentCreationSubmissionRefused() string }
			if errors.As(err, &refused) {
				sendRefusal(channel, refused.DocumentCreationSubmissionRefused())
				return
			}
			c.hub.logger.Error("chat message error", "error", err, "session_id", payload.ChatID)
			// Route through streamFn (emit) so the error is seq'd, buffered for
			// replay, and dispatched to EVERY subscriber — not just the still-
			// connected originator. Follow with a terminal `done` so a second tab
			// or a client that reconnects after the failure leaves the streaming
			// state instead of spinning forever.
			// Only speak if the handler stayed silent. When it already
			// streamed a classified error, adding this one buried the useful
			// message under a contentless one.
			if !streamedError {
				streamFn(ChatEvent{Type: "error", Content: "an error occurred processing your message"})
			}
			streamFn(ChatEvent{Type: "done", Content: ""})
		}
	}()
}

// withClientMessageID names the send an error event is about while its message
// is not saved. The metadata is copied: the handler may still hold it.
func withClientMessageID(metadata any, id string) any {
	if id == "" {
		return metadata
	}
	known, ok := metadata.(map[string]any)
	if !ok && metadata != nil {
		return metadata
	}
	named := make(map[string]any, len(known)+1)
	for key, value := range known {
		named[key] = value
	}
	named["client_message_id"] = id
	return named
}
