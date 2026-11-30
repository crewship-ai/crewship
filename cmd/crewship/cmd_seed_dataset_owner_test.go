package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetLiveChatTemporarySession(t *testing.T) {
	revoked := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/auth/sessions":
			fmt.Fprint(w, `[{"id":"browser"},{"id":"seed","is_current":true}]`)
		case "POST /api/v1/auth/sessions/seed/revoke":
			revoked = true
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	if err := closeDatasetSession(cli.NewClient(srv.URL, "test", showcaseTestWS)); err != nil || !revoked {
		t.Fatalf("revoked=%v err=%v", revoked, err)
	}
}
