package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/ws"
)

// POST /api/v1/agents/{agentId}/chats/start — the first send of a new agent
// chat (PRD chat v5, B10 · N5, N5a, N5b).
//
// The new chat page creates nothing until the person sends. The send then has
// to do four things that used to be four requests made at four moments: create
// the chat, store the files picked before it existed, let the browser import a
// workbook into a Sheet tied to it, and send the message. Each of those can
// fail or be retried on its own, and a double click or a retry after a timeout
// must never produce a second chat or a second message.
//
// One idempotency key carries all of it: the client's `client_request_id`,
// unique per person and workspace. The first request that names a key creates
// the chat and records the pair in chat_start_requests; every later request
// with the key continues THAT chat. So the protocol is resumable by
// construction:
//
//   - `send=false` with files: create (or find) the chat, store the files.
//     Repeating it stores nothing twice — attachments are unique per chat,
//     digest and name.
//   - the browser imports a workbook into a Sheet tied to the chat, if any.
//   - `send=true` with the content: send the message once. The message id is
//     recorded; a repeat answers it instead of sending again.
//   - `queue_if_busy=true` (the Chat v5 page): when the agent is busy with
//     another run, the message is accepted into the new chat's queue and the
//     request answers 202 `state:"queued"` with the queue `item_id`. The item
//     id is recorded against the key, so a repeat answers "queued" again
//     instead of queuing a second copy. The item is also queued under a
//     client message id (`client_message_id`, or the key when the request
//     names none), so a repeat whose earlier answer never recorded the item
//     still finds it in the queue instead of queuing it again. Once the
//     queued item is gone without having run (the person removed it), a
//     repeat answers 409 `queued_removed`, never the stale item id. Without
//     it a busy agent keeps the message as not run (`state:"not_run"`), as
//     before.
//
// A request that fails after the chat exists answers with the chat id, so the
// client keeps the text and files in the composer and retries with the same
// key. Nothing is rolled back: an empty chat that a retry resumes is safer than
// a delete racing the retry.
type ChatStartHandler struct {
	db     *sql.DB
	logger *slog.Logger
	proxy  *ProxyHandler
	submit chatSubmitter
	// inflight holds one entry per key whose request is running. A second
	// request with the same key (a double click, a retry) waits for the
	// first to finish and then reads its stored outcome; requests with
	// other keys never wait, also while the first send waits up to `wait`
	// for a cold start. An entry lives only while its request runs.
	inflightMu sync.Mutex
	inflight   map[string]chan struct{}
	// wait bounds how long a request waits for the human turn to be saved.
	wait time.Duration
	// betweenQueuedReads, when set (tests), runs between the transcript and
	// queue reads of queuedFirstMessage.
	betweenQueuedReads func()
}

// chatSubmitter is the hub's server-side send (ws.Hub). An interface so tests
// can drive the handler without a live agent.
type chatSubmitter interface {
	SubmitChatMessage(ctx context.Context, userID, chatID, content string, opt ws.ChatMessageOption) (ws.SubmitResult, error)
	ChatRunActive(userID, chatID string) bool
}

// NewChatStartHandler wires the first-send endpoint.
func NewChatStartHandler(db *sql.DB, logger *slog.Logger, proxy *ProxyHandler, submit chatSubmitter) *ChatStartHandler {
	return &ChatStartHandler{db: db, logger: logger, proxy: proxy, submit: submit, wait: 60 * time.Second}
}

var chatStartKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

// chatStartClientMessageIDPattern is send_message.client_message_id's rule
// (ws.validClientMessageID), sized to chatqueue.MaxClientMessageIDBytes.
var chatStartClientMessageIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

const (
	chatStartMaxContent  = 256 << 10
	chatStartMaxMetadata = 64 << 10
)

// chatStartAttachment is one stored file as both chat upload doors answer it.
// AgentPath is empty for a blob-stored attachment (Storage "blob"): its bytes
// are outside the container and an agent reads them by ID.
type chatStartAttachment struct {
	Filename  string `json:"filename"`
	Size      int    `json:"size"`
	Path      string `json:"path"`
	AgentPath string `json:"agent_path"`
	ID        string `json:"id"`
	Storage   string `json:"storage"`
}

type chatStartResponse struct {
	ChatID    string `json:"chat_id"`
	MessageID string `json:"message_id,omitempty"`
	State     string `json:"state"` // prepared · sent · not_run · sending · queued
	// ItemID is the chat queue item of a queued first message (state queued).
	ItemID   string `json:"item_id,omitempty"`
	Replayed bool   `json:"replayed"`
	// Duplicate is true when the send repeated a client message id the
	// server had already accepted in this chat (safe retry): nothing was
	// sent now, and message_id / item_id name the original.
	Duplicate   bool                  `json:"duplicate,omitempty"`
	Attachments []chatStartAttachment `json:"attachments"`
}

type chatStartInput struct {
	key     string
	content string
	send    bool
	// queueIfBusy: the client understands a queued answer (Chat v5).
	queueIfBusy bool
	// clientMessageID is the queue item's client message id: the request's
	// client_message_id, or the key itself.
	clientMessageID string
	metadata        map[string]any
	files           []*multipart.FileHeader
}

// Start handles POST /api/v1/agents/{agentId}/chats/start.
func (h *ChatStartHandler) Start(w http.ResponseWriter, r *http.Request) {
	receivedAt := time.Now()
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	user := UserFromContext(r.Context())
	if user == nil || user.ID == "" || workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "auth required")
		return
	}
	// The send runs on the hub with the person's identity, not the token's
	// scope fence, exactly like a socket ticket (WsToken) or a rerun. A
	// limited token creates and sends nothing here.
	if limitedChatToken(r.Context()) {
		replyError(w, http.StatusForbidden, "scoped_token_chat_unavailable")
		return
	}
	// The send path behind this endpoint is the trusted socket path. A
	// restricted member keeps the restricted chat flow, which this does not
	// replace.
	member, err := (access.Store{DB: h.db}).Membership(r.Context(), user.ID, workspaceID)
	if err != nil || member.Mode != "trusted" {
		noteUploadRefusal(r, uploadRefusedRestricted)
		replyErrorCode(w, http.StatusForbidden, "Start this chat from the standard chat page.", "restricted_member", "")
		return
	}

	// A multipart start carries files. Refuse it before the body is read, so
	// only a member who may upload gets the long upload read window.
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media == "multipart/form-data" && !canRole(RoleFromContext(r.Context()), "create") {
		noteUploadRefusal(r, uploadRefusedRole)
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	in, ok := h.readInput(w, r)
	if !ok {
		return
	}
	if len(in.files) > 0 && !canRole(RoleFromContext(r.Context()), "create") {
		noteUploadRefusal(r, uploadRefusedRole)
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	release, ok := h.enter(r.Context(), workspaceID+"\x00"+user.ID+"\x00"+in.key)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "The first message is still being sent.", "code": "in_progress"})
		return
	}
	defer release()

	chatID, messageID, queuedItemID, created, status, msg := h.claim(r.Context(), workspaceID, user.ID, agentID, in.key)
	if status != 0 {
		replyError(w, status, msg)
		return
	}
	out := chatStartResponse{ChatID: chatID, State: "prepared", Replayed: !created, Attachments: []chatStartAttachment{}}
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}

	if len(in.files) > 0 {
		scope, ok := h.proxy.resolveChatUploadScope(w, r, agentID, chatID, workspaceID)
		if !ok {
			return
		}
		for _, fh := range in.files {
			att, status, msg := h.storeAttachment(r, workspaceID, chatID, scope, fh)
			if status != 0 {
				writeJSON(w, status, map[string]any{"error": msg, "chat_id": chatID, "code": "attachment_failed"})
				return
			}
			out.Attachments = append(out.Attachments, att)
		}
	}

	if !in.send {
		writeJSON(w, code, out)
		return
	}
	if messageID != "" {
		out.MessageID, out.State, out.Replayed = messageID, "sent", true
		writeJSON(w, http.StatusOK, out)
		return
	}
	if queuedItemID != "" {
		// An earlier request with this key queued the message. Once the
		// queue has run it, the chat holds it and the key answers it as
		// sent; until then the answer is the same queue item, never a
		// second copy.
		saved, queued, err := h.queuedFirstMessage(r.Context(), chatID, queuedItemID)
		if err != nil {
			replyInternalError(w, h.logger, "read queued first chat message", err)
			return
		}
		if saved != "" {
			if err := h.recordMessage(r.Context(), workspaceID, user.ID, in.key, saved); err != nil {
				replyInternalError(w, h.logger, "record first chat message", err)
				return
			}
			out.MessageID, out.State, out.Replayed = saved, "sent", true
			writeJSON(w, http.StatusOK, out)
			return
		}
		if !queued {
			// Removed from the queue before it ran: answering the old item
			// would point the client at a message that no longer exists.
			writeJSON(w, http.StatusConflict, map[string]any{"error": "The queued message was removed before it was sent.", "chat_id": chatID, "code": "queued_removed"})
			return
		}
		out.State, out.ItemID, out.Replayed = "queued", queuedItemID, true
		writeJSON(w, http.StatusAccepted, out)
		return
	}
	if h.submit == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "chat not available", "chat_id": chatID})
		return
	}
	// A previous attempt may have saved the message and then lost its answer
	// (timeout, dropped connection). The chat is new and only this key writes
	// its first human turn, so a saved user message IS that attempt's.
	if h.submit.ChatRunActive(user.ID, chatID) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "The first message is still being sent.", "chat_id": chatID, "code": "in_progress"})
		return
	}
	if saved, err := h.savedFirstMessage(r.Context(), chatID); err != nil {
		replyInternalError(w, h.logger, "read first chat message", err)
		return
	} else if saved != "" {
		if err := h.recordMessage(r.Context(), workspaceID, user.ID, in.key, saved); err != nil {
			replyInternalError(w, h.logger, "record first chat message", err)
			return
		}
		out.MessageID, out.State, out.Replayed = saved, "sent", true
		writeJSON(w, http.StatusOK, out)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.wait)
	defer cancel()
	opt := ws.ChatMessageOption{
		ReceivedAt: receivedAt,
		Metadata:   in.metadata,
		// Only the Chat v5 new-chat page calls this route; it opts into the
		// v5 run behaviour a socket client asks for per send_message.
		DeferOnMissingCredential: true,
		NativeAttachments:        true,
		StreamReasoning:          true,
		// Queue instead of refuse only for a client that reads "queued".
		QueueIfBusy: in.queueIfBusy,
		// A repeat of this request finds the item it queued, also when
		// recording it against the key below failed.
		ClientMessageID: in.clientMessageID,
	}
	// The run, and a message kept waiting for a model credential, are bound
	// to the session that sent it, as on the socket: revoking the session
	// ends them.
	if original := auth.OriginalCredentialFromContext(r.Context()); original != nil {
		opt.OriginalCredential = *original
	}
	res, err := h.submit.SubmitChatMessage(ctx, user.ID, chatID, in.content, opt)
	switch {
	case err == nil && res.Duplicate:
		// The client message id was already accepted (an earlier attempt
		// whose answer was lost): answer that send, record it, start nothing.
		out.Replayed, out.Duplicate = true, true
		switch {
		case res.MessageID != "":
			if rerr := h.recordMessage(r.Context(), workspaceID, user.ID, in.key, res.MessageID); rerr != nil {
				h.logger.Error("record first chat message", "error", rerr, "chat_id", chatID)
			}
			out.MessageID, out.State = res.MessageID, "sent"
			writeJSON(w, http.StatusOK, out)
		case res.Queued && res.QueuedItemID != "":
			if rerr := h.recordQueued(r.Context(), workspaceID, user.ID, in.key, res.QueuedItemID); rerr != nil {
				h.logger.Error("record queued first chat message", "error", rerr, "chat_id", chatID)
			}
			out.State, out.ItemID = "queued", res.QueuedItemID
			writeJSON(w, http.StatusAccepted, out)
		default:
			writeJSON(w, http.StatusConflict, map[string]any{"error": "The queued message was removed before it was sent.", "chat_id": chatID, "code": "queued_removed", "duplicate": true})
		}
	case errors.Is(err, ws.ErrSendInProgress):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "The first message is still being sent.", "chat_id": chatID, "code": "in_progress"})
	case err == nil && res.Queued && res.QueuedItemID != "":
		if rerr := h.recordQueued(r.Context(), workspaceID, user.ID, in.key, res.QueuedItemID); rerr != nil {
			// Safe to answer queued: a repeat with this key sends the same
			// client message id, and the queue answers the same item.
			h.logger.Error("record queued first chat message", "error", rerr, "chat_id", chatID)
		}
		out.State, out.ItemID = "queued", res.QueuedItemID
		writeJSON(w, http.StatusAccepted, out)
	case err == nil && res.MessageID != "":
		if rerr := h.recordMessage(r.Context(), workspaceID, user.ID, in.key, res.MessageID); rerr != nil {
			h.logger.Error("record first chat message", "error", rerr, "chat_id", chatID)
		}
		out.MessageID, out.State = res.MessageID, "sent"
		if res.NotRun {
			out.State = "not_run"
		}
		writeJSON(w, code, out)
	case err == nil:
		// The handler returned without saving a human turn and without an
		// error: nothing to record, nothing lost. Treat as not sent.
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "The message was not sent. Try again.", "chat_id": chatID, "code": "not_sent"})
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		out.State = "sending"
		writeJSON(w, http.StatusAccepted, out)
	case errors.Is(err, ws.ErrServerCapacity):
		// The agent is free but the server or its crew has no run place.
		body := map[string]any{"error": "The server has no free place to run agents right now. Try again in a moment.", "chat_id": chatID, "code": ws.ServerCapacityCode}
		if errors.Is(err, ws.ErrCrewCapacity) {
			body["error"] = "This crew already runs as many agents as it can at once. Try again when one of them finishes, or ask an admin to raise the crew's memory or agent limit."
			body[ws.CapacityScopeKey] = ws.CapacityScopeCrew
		}
		writeJSON(w, http.StatusTooManyRequests, body)
	case errors.Is(err, ws.ErrAgentBusy), errors.Is(err, ws.ErrRunInProgress):
		notice := "The agent is busy with another run right now. Try again in a moment."
		// A work item parked for reconciliation holds the agent: trying again
		// would not help, so say what to check instead.
		if held := (*ws.HeldForReconciliation)(nil); errors.As(err, &held) && held.Notice != "" {
			notice = held.Notice
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": notice, "chat_id": chatID, "code": "agent_busy"})
	case errors.Is(err, ws.ErrCrewProvisioning):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "The agent's workspace is being prepared. Send again in a minute.", "chat_id": chatID, "code": "provisioning"})
	case errors.Is(err, ws.ErrChatUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Chat is not available right now. Try again in a moment.", "chat_id": chatID, "code": "unavailable"})
	case errors.Is(err, ws.ErrChatAccessDenied):
		replyError(w, http.StatusNotFound, "Chat not found")
	default:
		h.logger.Warn("chat start send failed", "error", err, "chat_id", chatID)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "The message was not sent. Try again.", "chat_id": chatID, "code": "not_sent"})
	}
}

// enter waits until no other request with key is running, then marks key as
// running. release ends that mark and wakes the requests waiting on it, which
// then read the stored outcome (the claim row) instead of sending again.
// ok is false when ctx ended while waiting.
func (h *ChatStartHandler) enter(ctx context.Context, key string) (release func(), ok bool) {
	for {
		h.inflightMu.Lock()
		running, busy := h.inflight[key]
		if !busy {
			if h.inflight == nil {
				h.inflight = map[string]chan struct{}{}
			}
			done := make(chan struct{})
			h.inflight[key] = done
			h.inflightMu.Unlock()
			return func() {
				h.inflightMu.Lock()
				delete(h.inflight, key)
				h.inflightMu.Unlock()
				close(done)
			}, true
		}
		h.inflightMu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return nil, false
		}
	}
}

func (h *ChatStartHandler) readInput(w http.ResponseWriter, r *http.Request) (chatStartInput, bool) {
	var in chatStartInput
	var rawMeta string
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media == "multipart/form-data" {
		if !parseChatMultipart(w, r, chatBatchLimit(r)+chatFormOverhead) {
			return in, false
		}
		in.key = r.FormValue("client_request_id")
		in.content = r.FormValue("content")
		in.send = r.FormValue("send") == "true" || r.FormValue("send") == "1"
		in.queueIfBusy = r.FormValue("queue_if_busy") == "true" || r.FormValue("queue_if_busy") == "1"
		in.clientMessageID = r.FormValue("client_message_id")
		rawMeta = r.FormValue("metadata")
		if r.MultipartForm != nil {
			in.files = r.MultipartForm.File["file"]
		}
	} else {
		var body struct {
			ClientRequestID string          `json:"client_request_id"`
			Content         string          `json:"content"`
			Send            bool            `json:"send"`
			QueueIfBusy     bool            `json:"queue_if_busy"`
			ClientMessageID string          `json:"client_message_id"`
			Metadata        json.RawMessage `json:"metadata"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			replyError(w, http.StatusBadRequest, "Invalid request")
			return in, false
		}
		in.key, in.content, in.send, in.queueIfBusy = body.ClientRequestID, body.Content, body.Send, body.QueueIfBusy
		in.clientMessageID = body.ClientMessageID
		if len(body.Metadata) > 0 && string(body.Metadata) != "null" {
			rawMeta = string(body.Metadata)
		}
	}
	if !chatStartKeyPattern.MatchString(in.key) {
		replyError(w, http.StatusBadRequest, "client_request_id must be 8–128 letters, digits, - or _")
		return in, false
	}
	if in.clientMessageID == "" {
		in.clientMessageID = in.key
	} else if !chatStartClientMessageIDPattern.MatchString(in.clientMessageID) {
		replyError(w, http.StatusBadRequest, "client_message_id must be 1–128 letters, digits, . _ : or -")
		return in, false
	}
	if len(in.content) > chatStartMaxContent {
		replyError(w, http.StatusRequestEntityTooLarge, "message too long")
		return in, false
	}
	if in.send && strings.TrimSpace(in.content) == "" {
		replyError(w, http.StatusBadRequest, "content is required to send")
		return in, false
	}
	if rawMeta != "" {
		if len(rawMeta) > chatStartMaxMetadata {
			replyError(w, http.StatusRequestEntityTooLarge, "metadata too large")
			return in, false
		}
		// Untrusted, like a socket send's metadata: the chat handler validates
		// what it understands and drops the rest.
		if err := json.Unmarshal([]byte(rawMeta), &in.metadata); err != nil {
			replyError(w, http.StatusBadRequest, "metadata must be a JSON object")
			return in, false
		}
	}
	if len(in.files) > 8 {
		replyError(w, http.StatusBadRequest, "too many files in one request")
		return in, false
	}
	// Refuse a bad name before the chat is claimed, so a refused upload does
	// not leave an empty chat behind.
	for _, fh := range in.files {
		if _, msg := chatAttachmentFilename(fh.Filename); msg != "" {
			replyError(w, http.StatusBadRequest, msg)
			return in, false
		}
	}
	return in, true
}

// claim returns the chat this key names, creating it on first use. A key
// reused for another agent is a conflict, never a silent second chat.
func (h *ChatStartHandler) claim(ctx context.Context, workspaceID, userID, agentID, key string) (chatID, messageID, queuedItemID string, created bool, status int, msg string) {
	var existingAgent string
	var existingMessage, existingQueued sql.NullString
	err := h.db.QueryRowContext(ctx, `SELECT s.agent_id, s.chat_id, s.message_id, s.queued_item_id FROM chat_start_requests s
		JOIN chats c ON c.id = s.chat_id AND c.workspace_id = s.workspace_id
		WHERE s.workspace_id = ? AND s.user_id = ? AND s.client_request_id = ?`,
		workspaceID, userID, key).Scan(&existingAgent, &chatID, &existingMessage, &existingQueued)
	if err == nil {
		if existingAgent != agentID {
			return "", "", "", false, http.StatusConflict, "This request already started a chat with another agent."
		}
		return chatID, existingMessage.String, existingQueued.String, false, 0, ""
	}
	if !errors.Is(err, sql.ErrNoRows) {
		h.logger.Error("chat start lookup", "error", err)
		return "", "", "", false, http.StatusInternalServerError, "Internal server error"
	}

	found, err := agentExists(ctx, h.db, agentID, workspaceID)
	if err != nil {
		h.logger.Error("chat start agent lookup", "error", err)
		return "", "", "", false, http.StatusInternalServerError, "Internal server error"
	}
	if !found {
		return "", "", "", false, http.StatusNotFound, "Agent not found"
	}

	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		h.logger.Error("chat start begin", "error", err)
		return "", "", "", false, http.StatusInternalServerError, "Internal server error"
	}
	defer func() { _ = tx.Rollback() }()
	// A ledger row whose chat was deleted is stale: the key starts over.
	if _, err := tx.ExecContext(ctx, `DELETE FROM chat_start_requests WHERE workspace_id = ? AND user_id = ? AND client_request_id = ?`,
		workspaceID, userID, key); err != nil {
		h.logger.Error("chat start clear stale", "error", err)
		return "", "", "", false, http.StatusInternalServerError, "Internal server error"
	}
	chatID = generateCUID()
	res, err := tx.ExecContext(ctx,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, status, origin, last_activity_at)
		 SELECT ?, ?, ?, ?, 'ACTIVE', 'UI', ?
		 WHERE EXISTS (SELECT 1 FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL)`,
		chatID, agentID, workspaceID, userID, isoMillisNow(), agentID, workspaceID)
	if err != nil {
		h.logger.Error("chat start create chat", "error", err)
		return "", "", "", false, http.StatusInternalServerError, "Internal server error"
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", "", "", false, http.StatusNotFound, "Agent not found"
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO chat_start_requests (workspace_id, user_id, client_request_id, agent_id, chat_id) VALUES (?, ?, ?, ?, ?)`,
		workspaceID, userID, key, agentID, chatID); err != nil {
		h.logger.Error("chat start record key", "error", err)
		return "", "", "", false, http.StatusInternalServerError, "Internal server error"
	}
	if err := tx.Commit(); err != nil {
		h.logger.Error("chat start commit", "error", err)
		return "", "", "", false, http.StatusInternalServerError, "Internal server error"
	}
	return chatID, "", "", true, 0, ""
}

func (h *ChatStartHandler) recordMessage(ctx context.Context, workspaceID, userID, key, messageID string) error {
	_, err := h.db.ExecContext(ctx,
		`UPDATE chat_start_requests SET message_id = ? WHERE workspace_id = ? AND user_id = ? AND client_request_id = ? AND message_id IS NULL`,
		messageID, workspaceID, userID, key)
	return err
}

// recordQueued stores the queue item of a first message that was queued, so a
// retry with the same key answers it instead of queuing the message again.
func (h *ChatStartHandler) recordQueued(ctx context.Context, workspaceID, userID, key, itemID string) error {
	_, err := h.db.ExecContext(ctx,
		`UPDATE chat_start_requests SET queued_item_id = ? WHERE workspace_id = ? AND user_id = ? AND client_request_id = ? AND message_id IS NULL AND queued_item_id IS NULL`,
		itemID, workspaceID, userID, key)
	return err
}

// queuedItemExists reports whether the chat's queue still holds itemID.
// queuedFirstMessage reads where a queued first message is now: saved in
// the chat (its id), still in the queue, or neither (removed before it ran).
// The queue saves the item as a transcript message before it deletes the
// queue row, so a message missing from both reads in one order may have
// moved between them: when the queue row is gone, the transcript is read
// again before the message counts as removed.
func (h *ChatStartHandler) queuedFirstMessage(ctx context.Context, chatID, itemID string) (saved string, queued bool, err error) {
	if saved, err = h.savedFirstMessage(ctx, chatID); err != nil || saved != "" {
		return saved, false, err
	}
	if h.betweenQueuedReads != nil {
		h.betweenQueuedReads()
	}
	if queued, err = h.queuedItemExists(ctx, chatID, itemID); err != nil || queued {
		return "", queued, err
	}
	saved, err = h.savedFirstMessage(ctx, chatID)
	return saved, false, err
}

func (h *ChatStartHandler) queuedItemExists(ctx context.Context, chatID, itemID string) (bool, error) {
	var one int
	err := h.db.QueryRowContext(ctx, `SELECT 1 FROM chat_queued_messages WHERE chat_id = ? AND id = ?`, chatID, itemID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (h *ChatStartHandler) savedFirstMessage(ctx context.Context, chatID string) (string, error) {
	var id string
	err := h.db.QueryRowContext(ctx,
		`SELECT id FROM conversation_messages WHERE session_id = ? AND role = 'user' ORDER BY ts ASC LIMIT 1`, chatID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// storeAttachment is AgentChatAttachment's reserve → write → publish, for one
// file of this request (ProxyHandler.storeChatAttachment). The attachments row
// is unique per chat, digest and name, so storing the same file again adopts
// the existing row.
func (h *ChatStartHandler) storeAttachment(r *http.Request, workspaceID, chatID string, scope chatAttachmentScope, fh *multipart.FileHeader) (chatStartAttachment, int, string) {
	filename, msg := chatAttachmentFilename(fh.Filename)
	if msg != "" {
		return chatStartAttachment{}, http.StatusBadRequest, msg
	}
	body, err := readChatUpload(fh)
	if err != nil {
		return chatStartAttachment{}, http.StatusBadRequest, "read upload body"
	}
	ref, status, msg := h.proxy.storeChatAttachment(r, workspaceID, chatID, filename, body, scope, "")
	if status != 0 {
		return chatStartAttachment{}, status, msg
	}
	return ref.uploadResponse(filename, len(body), scope), 0, ""
}
