package api

import (
	"net/http"
	"strings"
)

// SetCredentialWaitPoker wires the chat bridge's credential-wait sweeper
// (Chat v5 B9): after any successful credential mutation the bridge looks at
// chat messages that were kept because their agent had no model credential,
// and runs the ones whose agent can now pay for its model. The bridge also
// sweeps on a timer, so a credential path this does not cover is only slower,
// never lost.
func (r *Router) SetCredentialWaitPoker(poke func()) {
	if poke == nil {
		r.credentialWaitPoker.Store(nil)
		return
	}
	r.credentialWaitPoker.Store(&poke)
}

// credentialMutationRoute reports whether a mutation route can add or change
// a credential an agent's model is paid with.
func credentialMutationRoute(pattern string) bool {
	return strings.Contains(pattern, "credential") ||
		strings.HasPrefix(pattern, "/api/v1/provider-logins") ||
		strings.HasPrefix(pattern, "/api/v1/oauth/")
}

// statusRecorder captures the status a handler set. It overrides only
// WriteHeader: the body goes straight to the embedded ResponseWriter, never
// through code here. A handler that writes a body without WriteHeader, or
// writes nothing, answers 200 — net/http's own default — which is what a
// status still 0 after the handler returns means.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

// statusOrDefault is the status the client received.
func (s *statusRecorder) statusOrDefault() int {
	if s.status == 0 {
		return http.StatusOK
	}
	return s.status
}

// Unwrap keeps http.ResponseController working through the recorder.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// pokeCredentialWaitsAfter wraps a credential mutation handler: a 2xx answer
// pokes the sweeper. The poke never blocks the response.
func (r *Router) pokeCredentialWaitsAfter(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		h(rec, req)
		if st := rec.statusOrDefault(); st < 200 || st >= 300 {
			return
		}
		if poke := r.credentialWaitPoker.Load(); poke != nil {
			(*poke)()
		}
	}
}
