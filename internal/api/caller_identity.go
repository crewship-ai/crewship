package api

// Caller-identity resolution — the unified lookup that lets a
// handler ask "who is acting on this request?" without caring
// whether the request came in via JWT (dashboard), CLI token, or
// X-Internal-Token-vouched sidecar proxy.
//
// The three call paths put identity in three different places:
//
//   - JWT-authed dashboard call:   AuthMiddleware writes *AuthUser
//                                  into ctxUser (UserFromContext).
//   - CLI token call:              same as JWT — AuthMiddleware
//                                  resolves the token to its owning
//                                  user and writes *AuthUser too.
//   - Sidecar internal-token call: AuthMiddleware doesn't run on the
//                                  /api/v1/internal/* routes (they
//                                  use the internalAuth wrapper
//                                  instead, which doesn't carry user
//                                  identity). The sidecar's
//                                  proxyToAPIFiltered (coordinator.go)
//                                  passes X-Caller-User-Id on when a
//                                  request has it. Chat and the CLI do
//                                  not send it.
//
// CallerUserIDFromRequest checks both. An agent can put any id in that
// header, so it counts only with a signature over the workspace and the id
// (internaltoken.SignCaller). Without one the internal-auth layer refuses the
// request (unproven_caller.go), and here it names nobody.
//
// CallerSourceFromRequest exposes the parallel X-Caller-Source header
// for audit logging — "chat-ui", "cli-repl", or empty. It is never
// used for authorization decisions.

import "net/http"

// Caller source labels a request may carry. Nothing in Crewship sends them
// today. Audit log records the value verbatim.
const (
	CallerSourceChatUI  = "chat-ui"
	CallerSourceCLIRepl = "cli-repl"
)

// CallerUserIDFromRequest returns the person acting on this request in the
// workspace: the signed-in one, or the one an internal request names with a
// valid signature. It returns "" when nobody proved to be acting, which is
// how an agent's own tool call looks.
func CallerUserIDFromRequest(r *http.Request, workspaceID string) string {
	if u := UserFromContext(r.Context()); u != nil && u.ID != "" {
		return u.ID
	}
	if id := r.Header.Get("X-Caller-User-Id"); id != "" && verifyCallerSignature(r, workspaceID, id) {
		return id
	}
	return ""
}

// CallerSourceFromRequest returns the X-Caller-Source header. Empty
// string for autonomous-agent tool calls or for paths that don't
// propagate (e.g. direct JWT-authed dashboard calls — the source is
// implicit in the auth method, so we don't double-stamp).
//
// Use for audit log entries, never for authorization. Treat
// unknown values as opaque strings; the constants above are the
// values we expect today but the field is intentionally open so a
// new surface (e.g. "mobile-app") can land without a coordinated
// rollout.
func CallerSourceFromRequest(r *http.Request) string {
	return r.Header.Get("X-Caller-Source")
}
