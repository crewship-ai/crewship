package server

import (
	"net/http"
	"strings"
)

func managedIPCHandler(next http.Handler) http.Handler {
	return managedIPCHandlerWithRelay(next, nil)
}

// managedIPCHandlerWithRelay also serves CONNECT through relay, the crew
// egress relay (#5420). Without a relay CONNECT stays refused.
func managedIPCHandlerWithRelay(next http.Handler, relay http.Handler) http.Handler {
	mux := http.NewServeMux()
	for _, pattern := range []string{
		"GET /healthz",
		"/api/v1/internal/",
		"POST /api/v1/page-webhooks/{token}",
		"GET /api/v1/workspaces/{ws}/pipelines",
		"GET /api/v1/workspaces/{ws}/pipelines/{slug}",
		"POST /api/v1/workspaces/{ws}/pipelines/{slug}/dry_run",
	} {
		mux.Handle(pattern, next)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect && relay != nil {
			relay.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodHead || r.Method == http.MethodConnect || strings.ContainsAny(r.URL.Path, "\\\x00") || strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Host self-calls retain their loopback path. External plaintext requests
// cannot supply internal authority, including on public pipeline endpoints.
func managedPublicHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackPeer(r.RemoteAddr) && (strings.HasPrefix(r.URL.Path, "/api/v1/internal/") || r.Header.Get("X-Internal-Token") != "") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
