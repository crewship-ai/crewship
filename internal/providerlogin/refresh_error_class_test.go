package providerlogin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Only the provider's verdict on the grant is permanent. A 403 (often a proxy
// or WAF) and an OAuth error saying the server is unavailable are transient.
func TestOpenAIRefreshErrorClasses(t *testing.T) {
	for _, tc := range []struct {
		status    int
		body      string
		permanent bool
	}{
		{http.StatusBadRequest, `{"error":"invalid_grant"}`, true},
		{http.StatusUnauthorized, `{"error":"invalid_grant"}`, true},
		{http.StatusForbidden, `{"error":"access_denied"}`, false},
		{http.StatusBadRequest, `{"error":"temporarily_unavailable"}`, false},
		{http.StatusUnauthorized, `{"error":"server_error"}`, false},
		{http.StatusServiceUnavailable, `{}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		r := NewOpenAIRefresher(srv.Client())
		r.TokenURL = srv.URL
		_, err := r.Refresh(context.Background(), "rt.test")
		srv.Close()
		if err == nil || IsPermanent(err) != tc.permanent {
			t.Errorf("%d %s: err=%v permanent=%v, want permanent=%v", tc.status, tc.body, err, IsPermanent(err), tc.permanent)
		}
	}
}
