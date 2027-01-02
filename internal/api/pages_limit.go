package api

import (
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/pages"
)

// writePagesLimit renders the one refusal every page-creating path gives when
// the workspace is at its page cap: 422, kind "cap", code "pages_limit", the
// sentence stating the limit, and the numbers in detail. The cap of documents
// opened from chats answers the same way with code "chat_documents_limit",
// but never says how many there are: most are private to other people.
func writePagesLimit(w http.ResponseWriter, e *pages.LimitError) {
	if e.ChatDocuments {
		writeRejection(w, pageRejection{
			Kind:    "cap",
			Code:    "chat_documents_limit",
			Message: e.Error(),
			Detail:  map[string]any{"chat_documents_limit": e.Limit},
		})
		return
	}
	writeRejection(w, pageRejection{
		Kind:    "cap",
		Code:    "pages_limit",
		Message: e.Error(),
		Detail: map[string]any{
			"pages_existing": e.Existing,
			"pages_limit":    e.Limit,
		},
	})
}

// refusePagesLimit answers and returns true when the workspace has no room for
// one more page, or when that could not be found out. Only the answer read
// through the creating transaction decides; one read before it saves the work.
func (h *PageHandler) refusePagesLimit(w http.ResponseWriter, r *http.Request, q pages.Querier, wsID string) bool {
	err := pages.CheckCap(r.Context(), q, wsID)
	if err == nil {
		return false
	}
	if limit, ok := pagesLimitFrom(err); ok {
		writePagesLimit(w, limit)
	} else {
		replyInternalError(w, h.logger, "check page limit", err)
	}
	return true
}

// pagesLimitFrom reports whether err is the page-cap refusal.
func pagesLimitFrom(err error) (*pages.LimitError, bool) {
	var e *pages.LimitError
	return e, errors.As(err, &e)
}
