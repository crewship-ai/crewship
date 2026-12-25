package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientPageHeaders(t *testing.T) {
	h := securityHeadersMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), "https://runtime.example")
	get := func(path string) http.Header {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Header()
	}
	for _, path := range []string{"/c/ckabc123", "/c/assets/index-abc.js"} {
		header := get(path)
		csp := header.Get("Content-Security-Policy")
		if csp != clientPageContentSecurityPolicy || strings.Contains(csp, "unsafe") || strings.Contains(csp, "http") {
			t.Errorf("%s: policy %q", path, csp)
		}
		if got := header.Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("%s: Referrer-Policy %q", path, got)
		}
		if !strings.Contains(header.Get("X-Robots-Tag"), "noindex") || strings.Contains(header.Get("Permissions-Policy"), "self") {
			t.Errorf("%s: %v", path, header)
		}
	}
	if csp := get("/crews").Get("Content-Security-Policy"); !strings.Contains(csp, "https://runtime.example") {
		t.Errorf("the signed-in app lost its policy: %q", csp)
	}
}
