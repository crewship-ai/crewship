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

func TestSeedDatasetLiveChatNewOwnerNeedsPrivatePassword(t *testing.T) {
	for _, row := range []struct{ name, pw, members string }{{"missing default", "", "[]"}, {"explicit default", devDefaultPassword, "[]"}, {"unrelated member", "private-fixture-secret", `[{"user_id":"other","email":"demo@crewship.ai","role":"MEMBER"}]`}} {
		t.Run(row.name, func(t *testing.T) {
			t.Setenv("SEED_DEMO_EMAIL", "demo@crewship.ai")
			t.Setenv("SEED_DEMO_PASSWORD", row.pw)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Fatalf("unexpected mutation: %s", r.URL.Path)
				}
				if r.URL.Path == "/api/v1/auth/cli-token/validate" {
					fmt.Fprint(w, `{"user_id":"bootstrap"}`)
				} else {
					fmt.Fprint(w, row.members)
				}
			}))
			defer srv.Close()
			if _, _, err := datasetOwnerSession(t.Context(), cli.NewClient(srv.URL, "test", showcaseTestWS), t.TempDir()); err == nil {
				t.Fatal("unexpected owner admission")
			}
		})
	}
}
