package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Chat v5 B1: "Answer again" for the last finished turn and an edit of the
// person's last message. The contract lives in
// components/features/chat/v5/BACKEND-API.md.

// ChatRerunStarter starts an admitted rerun on the chat's live channel. The
// *ws.Hub satisfies it.
type ChatRerunStarter interface {
	StartChatRerun(ctx context.Context, userID, chatID, content string, req ws.RerunRequest, credential auth.OriginalCredential) (<-chan ws.RerunResult, error)
}

const (
	rerunIdempotencyTTL    = 24 * time.Hour
	rerunMaxKeyLen         = 128
	rerunMaxBody           = 256 << 10
	rerunDefaultAdmitWait  = 20 * time.Second
	rerunStoredResponseCap = 64 << 10
)

// ChatRerunHandler serves the answer-again, edit-last and context-summary
// routes.
type ChatRerunHandler struct {
	db      *sql.DB
	starter ChatRerunStarter
	logger  *slog.Logger
	// admitWait bounds how long a request waits for the admission before it
	// answers 503; the start keeps going and a retry with the same key
	// receives its outcome.
	admitWait time.Duration

	mu       sync.Mutex
	inflight map[string]*rerunAttempt
}

// rerunAttempt is one started request, shared by retries with its key.
type rerunAttempt struct {
	hash   string
	done   chan struct{}
	status int
	body   []byte
}

// NewChatRerunHandler builds the handler; starter may be nil (no chat
// runtime), which answers 503.
func NewChatRerunHandler(db *sql.DB, starter ChatRerunStarter, logger *slog.Logger) *ChatRerunHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &ChatRerunHandler{db: db, starter: starter, logger: logger, admitWait: rerunDefaultAdmitWait, inflight: map[string]*rerunAttempt{}}
}

type answerAgainRequest struct {
	TurnID           string `json:"turn_id"`
	ExpectedRevision *int64 `json:"expected_revision"`
	rerunOptIns
}

type editLastRequest struct {
	MessageID        string `json:"message_id"`
	Content          string `json:"content"`
	ExpectedRevision *int64 `json:"expected_revision"`
	rerunOptIns
}

// rerunOptIns are the Chat v5 send_message opt-ins a rerun honours.
type rerunOptIns struct {
	NativeAttachments bool `json:"native_attachments,omitempty"`
	StreamReasoning   bool `json:"stream_reasoning,omitempty"`
}

// RerunAccepted is the 202 body.
type RerunAccepted struct {
	Status string `json:"status"`
	Kind   string `json:"kind"`
	ws.RerunAdmission
}

// RerunConflict is the 409 body.
type RerunConflict struct {
	Error    string `json:"error"`
	Reason   string `json:"reason"`
	Revision int64  `json:"revision"`
}

// AnswerAgain handles POST /api/v1/agents/{agentId}/chats/{chatId}/answer-again.
func (h *ChatRerunHandler) AnswerAgain(w http.ResponseWriter, r *http.Request) {
	var body answerAgainRequest
	userID, chatID, key, ok := h.admitRequest(w, r, &body)
	if !ok {
		return
	}
	body.TurnID = strings.TrimSpace(body.TurnID)
	if body.TurnID == "" || len(body.TurnID) > 200 {
		replyErrorCode(w, http.StatusBadRequest, "turn_id required", "invalid_request", "turn_id")
		return
	}
	req := ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: body.TurnID, ExpectedRevision: body.ExpectedRevision, NativeAttachments: body.NativeAttachments, StreamReasoning: body.StreamReasoning}
	h.run(w, r, userID, chatID, key, "", req)
}

// EditLast handles POST /api/v1/agents/{agentId}/chats/{chatId}/edit-last.
func (h *ChatRerunHandler) EditLast(w http.ResponseWriter, r *http.Request) {
	var body editLastRequest
	userID, chatID, key, ok := h.admitRequest(w, r, &body)
	if !ok {
		return
	}
	body.MessageID = strings.TrimSpace(body.MessageID)
	if body.MessageID == "" || len(body.MessageID) > 200 {
		replyErrorCode(w, http.StatusBadRequest, "message_id required", "invalid_request", "message_id")
		return
	}
	if strings.TrimSpace(body.Content) == "" || !utf8.ValidString(body.Content) {
		replyErrorCode(w, http.StatusBadRequest, "content required", "invalid_request", "content")
		return
	}
	req := ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: body.MessageID, ExpectedRevision: body.ExpectedRevision, NativeAttachments: body.NativeAttachments, StreamReasoning: body.StreamReasoning}
	h.run(w, r, userID, chatID, key, body.Content, req)
}

// admitRequest applies the send-message audience, the key and the body.
func (h *ChatRerunHandler) admitRequest(w http.ResponseWriter, r *http.Request, body any) (userID, chatID, key string, ok bool) {
	w.Header().Set("Cache-Control", "no-store")
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "unauthorized")
		return "", "", "", false
	}
	if limitedChatToken(r.Context()) {
		replyError(w, http.StatusForbidden, "scoped_token_chat_unavailable")
		return "", "", "", false
	}
	chatID = r.PathValue("chatId")
	if !h.chatVisible(r, user.ID, r.PathValue("agentId"), chatID) {
		replyError(w, http.StatusNotFound, "chat not found")
		return "", "", "", false
	}
	key = r.Header.Get("Idempotency-Key")
	if !validIdempotencyKey(key) {
		replyErrorCode(w, http.StatusBadRequest, "Idempotency-Key header required (1-128 visible characters)", "idempotency_key_required", "Idempotency-Key")
		return "", "", "", false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, rerunMaxBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return "", "", "", false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return "", "", "", false
	}
	return user.ID, chatID, key, true
}

func validIdempotencyKey(key string) bool {
	if key == "" || len(key) > rerunMaxKeyLen {
		return false
	}
	for _, c := range key {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// chatVisible is the audience a sender of this chat must have: the chat
// belongs to the agent in the path, in the current workspace, and the person
// can read it.
func (h *ChatRerunHandler) chatVisible(r *http.Request, userID, agentID, chatID string) bool {
	if agentID == "" || chatID == "" {
		return false
	}
	workspace := WorkspaceIDFromContext(r.Context())
	allowed, err := chataudience.CanReadInWorkspace(r.Context(), h.db, chatID, userID, workspace)
	if err != nil || !allowed {
		return false
	}
	var one int
	err = h.db.QueryRowContext(r.Context(), `SELECT 1 FROM chats WHERE id = ? AND agent_id = ?`, chatID, agentID).Scan(&one)
	return err == nil
}

func rerunRequestHash(req ws.RerunRequest, content string) string {
	sum := sha256.New()
	expected := "-"
	if req.ExpectedRevision != nil {
		expected = strconv.FormatInt(*req.ExpectedRevision, 10)
	}
	optIns := strconv.FormatBool(req.NativeAttachments) + "," + strconv.FormatBool(req.StreamReasoning)
	for _, part := range []string{req.Kind, req.TurnID, expected, optIns, content} {
		_, _ = io.WriteString(sum, part)
		_, _ = sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// run starts the rerun once per key and answers with its stored outcome.
//
// h.mu guards only the in-flight map: the first request for a key puts its
// attempt there and then, without the lock, reads the stored outcome and
// starts the run. Requests with the same key wait on that attempt; requests
// with other keys never wait for its database read or its start.
func (h *ChatRerunHandler) run(w http.ResponseWriter, r *http.Request, userID, chatID, key, content string, req ws.RerunRequest) {
	hash := rerunRequestHash(req, content)
	slot := userID + "\x00" + chatID + "\x00" + key

	for {
		h.mu.Lock()
		attempt, running := h.inflight[slot]
		if !running {
			attempt = &rerunAttempt{hash: hash, done: make(chan struct{})}
			h.inflight[slot] = attempt
		}
		h.mu.Unlock()
		if !running {
			h.lead(w, r, userID, chatID, key, slot, content, req, attempt)
			return
		}
		if attempt.hash != hash {
			replyErrorCode(w, http.StatusUnprocessableEntity, "This Idempotency-Key was used for a different request.", "idempotency_key_reused", "Idempotency-Key")
			return
		}
		if !h.await(w, r, attempt, true) {
			// The first request ended without an outcome a retry must get
			// again (a read or start error): try again from the top.
			continue
		}
		return
	}
}

// lead is the first request of a key: it owns attempt until it settles it
// (stored replay, start, or a failure nobody else should receive).
func (h *ChatRerunHandler) lead(w http.ResponseWriter, r *http.Request, userID, chatID, key, slot, content string, req ws.RerunRequest, attempt *rerunAttempt) {
	abandon := func() {
		h.mu.Lock()
		delete(h.inflight, slot)
		h.mu.Unlock()
		close(attempt.done)
	}
	status, body, stored, err := h.storedOutcome(r.Context(), userID, chatID, key)
	if err != nil {
		abandon()
		replyInternalError(w, h.logger, "read rerun idempotency record", err)
		return
	}
	if stored {
		if body.hash != attempt.hash {
			abandon()
			replyErrorCode(w, http.StatusUnprocessableEntity, "This Idempotency-Key was used for a different request.", "idempotency_key_reused", "Idempotency-Key")
			return
		}
		attempt.status, attempt.body = status, body.response
		abandon()
		w.Header().Set("Idempotent-Replayed", "true")
		writeRaw(w, status, body.response)
		return
	}
	if h.starter == nil {
		abandon()
		replyError(w, http.StatusServiceUnavailable, "chat runs are not available")
		return
	}
	credential := auth.OriginalCredential{}
	if source := auth.OriginalCredentialFromContext(r.Context()); source != nil {
		credential = *source
	}
	results, err := h.starter.StartChatRerun(context.WithoutCancel(r.Context()), userID, chatID, content, req, credential)
	if err != nil {
		abandon()
		h.replyStartError(w, err)
		return
	}
	done := beginBackgroundWork()
	go func() {
		defer done()
		h.settle(userID, chatID, key, slot, req.Kind, attempt, <-results)
	}()
	h.await(w, r, attempt, false)
}

// await answers with attempt's outcome once it is settled. It reports false
// when the attempt ended without one (only a waiting duplicate sees that).
func (h *ChatRerunHandler) await(w http.ResponseWriter, r *http.Request, attempt *rerunAttempt, duplicate bool) bool {
	timer := time.NewTimer(h.admitWait)
	defer timer.Stop()
	select {
	case <-attempt.done:
		if attempt.status == 0 {
			return false
		}
		if duplicate {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		writeRaw(w, attempt.status, attempt.body)
	case <-timer.C:
		w.Header().Set("Retry-After", "2")
		replyErrorCode(w, http.StatusServiceUnavailable, "The new version is still starting. Retry with the same Idempotency-Key.", "rerun_pending", "")
	case <-r.Context().Done():
	}
	return true
}

// settle turns the start's single result into the stored HTTP outcome.
func (h *ChatRerunHandler) settle(userID, chatID, key, slot, kind string, attempt *rerunAttempt, res ws.RerunResult) {
	status, body, keep := rerunOutcome(kind, res)
	if !keep {
		h.logger.Warn("chat rerun did not start", "chat_id", chatID, "kind", kind, "error", res.Err)
	}
	raw, _ := json.Marshal(body)
	attempt.status, attempt.body = status, raw
	if keep {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := h.storeOutcome(ctx, userID, chatID, key, attempt.hash, status, raw); err != nil {
			h.logger.Warn("store rerun idempotency record failed", "chat_id", chatID, "error", err)
		}
		cancel()
	}
	h.mu.Lock()
	delete(h.inflight, slot)
	h.mu.Unlock()
	close(attempt.done)
}

// rerunOutcome maps a start result to an HTTP status and body. keep is true
// for outcomes a retry must receive again: an admission and a refusal that
// stays true. A run still active or a busy agent is not kept: once it is
// free, the same key must be able to start.
func rerunOutcome(kind string, res ws.RerunResult) (int, any, bool) {
	if res.Admission != nil {
		a := *res.Admission
		if a.SupersededMessageIDs == nil {
			a.SupersededMessageIDs = []string{}
		}
		return http.StatusAccepted, RerunAccepted{Status: "accepted", Kind: kind, RerunAdmission: a}, true
	}
	var refusal *ws.RerunRefusal
	if errors.As(res.Err, &refusal) {
		transient := refusal.Reason == ws.RerunRunActive || refusal.Reason == ws.RerunAgentBusy
		return http.StatusConflict, RerunConflict{Error: refusal.Message, Reason: refusal.Reason, Revision: refusal.Revision}, !transient
	}
	if errors.Is(res.Err, ws.ErrAgentBusy) {
		return http.StatusConflict, RerunConflict{Error: "The agent is busy. Try again once it is free.", Reason: ws.RerunAgentBusy}, false
	}
	return http.StatusInternalServerError, map[string]string{"error": "The new version could not start."}, false
}

func (h *ChatRerunHandler) replyStartError(w http.ResponseWriter, err error) {
	var refusal *ws.RerunRefusal
	switch {
	case errors.As(err, &refusal):
		// Not stored: the refusal came before anything ran, and a retry once
		// the running reply ended should be able to start.
		writeJSON(w, http.StatusConflict, RerunConflict{Error: refusal.Message, Reason: refusal.Reason, Revision: refusal.Revision})
	case errors.Is(err, ws.ErrRerunForbidden):
		replyError(w, http.StatusNotFound, "chat not found")
	default:
		replyError(w, http.StatusServiceUnavailable, "chat runs are not available")
	}
}

type storedRerun struct {
	hash     string
	response []byte
}

func (h *ChatRerunHandler) storedOutcome(ctx context.Context, userID, chatID, key string) (int, storedRerun, bool, error) {
	var status int
	var stored storedRerun
	var response string
	cutoff := time.Now().UTC().Add(-rerunIdempotencyTTL).Format("2006-01-02T15:04:05.000Z")
	err := h.db.QueryRowContext(ctx, `SELECT request_hash, status_code, response FROM chat_rerun_requests
		WHERE user_id = ? AND chat_id = ? AND idempotency_key = ? AND created_at > ?`, userID, chatID, key, cutoff).Scan(&stored.hash, &status, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, stored, false, nil
	}
	if err != nil {
		return 0, stored, false, err
	}
	stored.response = []byte(response)
	return status, stored, true, nil
}

func (h *ChatRerunHandler) storeOutcome(ctx context.Context, userID, chatID, key, hash string, status int, response []byte) error {
	if len(response) > rerunStoredResponseCap {
		return errors.New("rerun response too large to store")
	}
	cutoff := time.Now().UTC().Add(-rerunIdempotencyTTL).Format("2006-01-02T15:04:05.000Z")
	if _, err := h.db.ExecContext(ctx, `DELETE FROM chat_rerun_requests WHERE created_at <= ?`, cutoff); err != nil {
		return err
	}
	_, err := h.db.ExecContext(ctx, `INSERT INTO chat_rerun_requests (user_id, chat_id, idempotency_key, request_hash, status_code, response)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, chat_id, idempotency_key) DO UPDATE SET request_hash = excluded.request_hash,
			status_code = excluded.status_code, response = excluded.response, created_at = excluded.created_at`,
		userID, chatID, key, hash, status, string(response))
	return err
}

func writeRaw(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	_, _ = w.Write([]byte("\n"))
}

// ContextSummary handles GET /api/v1/agents/{agentId}/chats/{chatId}/context-summary:
// the latest summary of older messages composed into this chat's context
// (chat v5, B5). 200 with available=false when the last run summarised
// nothing or the summary is withheld under strict content privacy.
func (h *ChatRerunHandler) ContextSummary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if limitedChatToken(r.Context()) {
		replyError(w, http.StatusForbidden, "scoped_token_chat_unavailable")
		return
	}
	chatID := r.PathValue("chatId")
	if !h.chatVisible(r, user.ID, r.PathValue("agentId"), chatID) {
		replyError(w, http.StatusNotFound, "chat not found")
		return
	}
	summary, err := conversation.ReadContextSummary(r.Context(), h.db, chatID)
	if errors.Is(err, conversation.ErrNoContextSummary) {
		writeJSON(w, http.StatusOK, chatContextSummaryResponse{})
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "read context summary", err)
		return
	}
	writeJSON(w, http.StatusOK, chatContextSummaryResponse{
		Available:          true,
		RunID:              summary.RunID,
		SummarizedMessages: summary.SummarizedMessages,
		Summary:            summary.Summary,
		CreatedAt:          &summary.CreatedAt,
	})
}

// chatContextSummaryResponse is the context-summary body.
type chatContextSummaryResponse struct {
	Available          bool       `json:"available"`
	RunID              string     `json:"run_id,omitempty"`
	SummarizedMessages int        `json:"summarized_messages,omitempty"`
	Summary            string     `json:"summary,omitempty"`
	CreatedAt          *time.Time `json:"created_at,omitempty"`
}
