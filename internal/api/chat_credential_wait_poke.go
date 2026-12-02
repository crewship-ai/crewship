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

// statusRecorder captures the status a handler wrote.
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

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap keeps http.ResponseController working through the recorder.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// pokeCredentialWaitsAfter wraps a credential mutation handler: a 2xx answer
// pokes the sweeper. The poke never blocks the response.
func (r *Router) pokeCredentialWaitsAfter(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		h(rec, req)
		if rec.status < 200 || rec.status >= 300 {
			return
		}
		if poke := r.credentialWaitPoker.Load(); poke != nil {
			(*poke)()
		}
	}
}
