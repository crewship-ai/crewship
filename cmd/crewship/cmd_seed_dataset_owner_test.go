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

func TestSeedDatasetLiveChatForeignOwnerProtected(t *testing.T) {
	for _, row := range []struct{ name, email, pw, members string }{{"custom email missing password", "another@example.test", "", "[]"}, {"custom email default password", "another@example.test", devDefaultPassword, "[]"}, {"unrelated member", "demo@crewship.ai", "private-fixture-secret", `[{"user_id":"other","email":"demo@crewship.ai","role":"MEMBER"}]`}} {
		t.Run(row.name, func(t *testing.T) {
			t.Setenv("SEED_DEMO_EMAIL", row.email)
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

func TestSeedDatasetFullTourTagReceipt(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{{`{"tags":["group"]}`, false}, {`{"tags":["group"],"created":false}`, false}, {`{"tags":["group"],"created":true}`, true}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "PUT" || r.URL.Path != "/pipelines/far-away/tags" {
				t.Errorf("unexpected request %v", r.URL)
			}
			fmt.Fprint(w, tc.body)
		}))
		created, err := seedTourTag(cli.NewClient(srv.URL, "test", showcaseTestWS), "/pipelines", "far-away", "group")
		srv.Close()
		if err != nil || created != tc.want {
			t.Fatalf("got %v, %v", created, err)
		}
	}
}
