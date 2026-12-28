package api

import "net/http"

// sessionTagHeader carries the tag of the session a page was opened under
// (auth.SessionTag). The browser's cookies are shared by all its tabs, so a
// page still showing one session can send a request that carries another.
const sessionTagHeader = "X-Crewship-Session"

// reasonSessionChanged answers such a request. It is a 409, not a 401: the
// cookie is valid, and a client that refreshed or signed out over it would do
// that to the other session.
const reasonSessionChanged = "session_changed"

// refuseOtherSession answers 409 and returns true when r says it belongs to a
// session other than any of sids. It must run once they are verified and before
// the request has any effect, clearing cookies included. A request without the
// header (an older page, a client that is not a browser) is not checked.
func refuseOtherSession(w http.ResponseWriter, r *http.Request, tags interface{ IsSessionTag(tag, sid string) bool }, sids ...string) bool {
	values := r.Header.Values(sessionTagHeader)
	if len(values) == 0 {
		return false
	}
	other := len(values) != 1
	for _, sid := range sids {
		other = other || !tags.IsSessionTag(values[0], sid)
	}
	if !other {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	// Tells this 409 from a handler's own conflict before the body is read.
	w.Header().Set(sessionTagHeader, "changed")
	writeJSON(w, http.StatusConflict, map[string]string{"error": reasonSessionChanged, "code": reasonSessionChanged})
	return true
}
