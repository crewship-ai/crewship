package api

import (
	"net/http"
	"strings"

	"github.com/gorilla/websocket"
)

// A browser cannot add a header to a WebSocket, and its cookies are shared by
// all tabs, so the page brings the short-lived ticket of its own session
// (GET /api/v1/ws-token) in the list of offered subprotocols. It is never in
// the URL. The server only ever selects designProtocol, so no answer repeats
// the ticket.
const (
	designProtocol       = "crewship.design.v1"
	designTicketProtocol = "crewship.ticket."
	reasonTicketRequired = "session_ticket_required"
)

// refuseOtherDesignSession answers and returns true unless a request with a
// session cookie brings the ticket of that same session. It runs before the
// request has any effect; permissions and revocation are checked after it as
// for anybody. A CLI token names its own account and needs no ticket. A page
// from before tickets stays offline with its work; reading is not refused, as
// that would make it drop a canvas it may not have stored.
func (h *PageHandler) refuseOtherDesignSession(w http.ResponseWriter, r *http.Request) bool {
	if AuthKindFromContext(r.Context()) == AuthKindCLIToken {
		return false
	}
	var tickets []string
	for _, offered := range websocket.Subprotocols(r) {
		if ticket, ok := strings.CutPrefix(offered, designTicketProtocol); ok {
			tickets = append(tickets, ticket)
		}
	}
	if len(tickets) == 0 {
		if h.logger != nil {
			h.logger.Warn("design websocket refused: the page brought no session ticket")
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the live canvas needs a session ticket", "code": reasonTicketRequired})
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	user := UserFromContext(r.Context())
	if h.tickets == nil || user == nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return true
	}
	claims, err := h.tickets.ValidateWS(tickets[0])
	if err != nil || len(tickets) != 1 {
		replyError(w, http.StatusUnauthorized, "invalid or expired ws-token")
		return true
	}
	if claims.ID == user.ID && claims.Sid != "" && claims.Sid == user.SessionID {
		return false
	}
	w.Header().Set(sessionTagHeader, "changed")
	writeJSON(w, http.StatusConflict, map[string]string{"error": reasonSessionChanged, "code": reasonSessionChanged})
	return true
}
