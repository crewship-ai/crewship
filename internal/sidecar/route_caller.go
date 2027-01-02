package sidecar

import (
	"context"
	"net/http"
)

// routeCaller admits the agent behind a request to a route that acts with the
// crew's own token, and carries its verified run token on so the server can
// decide about the target. A token nobody issued, one of a finished run, and a
// missing one where agents have tokens are refused with 403.
//
// A sidecar without agent tokens passes the request on without a caller. The
// server then serves only what the whole crew may read and refuses every write.
// Knowing the caller never replaces the server's check of the target.
func (s *Server) routeCaller(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	_, _, run, present, ok := s.actingRunIdentity(r)
	if !present && !s.tokensProvisioned() {
		return r, true
	}
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{
			"error": "unrecognized agent token — send the per-agent token in $CREWSHIP_AGENT_TOKEN as Authorization: Bearer",
		})
		return r, false
	}
	if run == "" {
		return r, true
	}
	return r.WithContext(context.WithValue(r.Context(), routineSourceTokenKey{}, bearerToken(r))), true
}

// setRunProof puts the caller's verified run token on a request to the server.
func setRunProof(req *http.Request, ctx context.Context) {
	if token := routineSourceToken(ctx); token != "" {
		req.Header.Set("X-Crewship-Run-Token", token)
	}
}
