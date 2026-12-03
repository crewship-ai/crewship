package api

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"time"
)

// historyUnavailableCode marks a conversation history read that failed (chat
// recovery, PRD 6.0 O1). The crewshipd IPC read answers with the same code, so
// a client branches on one value whichever hop failed: it shows "Couldn't load
// this conversation" with the request id and keeps whatever transcript it was
// already showing, instead of treating the failure as an empty chat.
const historyUnavailableCode = "chat_history_unavailable"

// replyHistoryUnavailable answers a failed history read with status, the
// stable code and a request id that is logged next to the cause. The body
// carries no chat content and no internal detail.
func replyHistoryUnavailable(w http.ResponseWriter, logger *slog.Logger, status int, chatID string, cause error) {
	requestID := newHistoryRequestID()
	if logger != nil {
		logger.Error("chat history unavailable", "chat_id", chatID, "request_id", requestID, "error", cause)
	}
	w.Header().Set("X-Request-Id", requestID)
	writeJSON(w, status, map[string]string{
		"error":      "Couldn't load this conversation",
		"code":       historyUnavailableCode,
		"request_id": requestID,
	})
}

func newHistoryRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req_" + time.Now().UTC().Format("20060102T150405.000000000")
	}
	return "req_" + hex.EncodeToString(b[:])
}
