package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetInboxProducers(t *testing.T) {
	t.Run("resume signed deliveries and preserve history", func(t *testing.T) {
		created, interrupted := false, false
		count := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ws/pipeline-webhooks":
				if r.Method == "GET" {
					if created {
						fmt.Fprint(w, `[{"id":"hook","name":"example","target_pipeline_id":"pipe","enabled":true}]`)
					} else {
						fmt.Fprint(w, "[]")
					}
					return
				}
				if created {
					t.Error("duplicate webhook")
				}
				created = true
				fmt.Fprint(w, `{"id":"hook","token":"fixture","signing_secret":"fixture-secret"}`)
			case "/api/v1/inbox":
				if count < 3 {
					fmt.Fprint(w, `{"rows":[]}`)
				} else {
					fmt.Fprint(w, `{"rows":[{"id":"card","kind":"webhook_fire_failed","workspace_id":"ws","state":"resolved","source_id":"hook","payload":{"pipeline_id":"pipe"}}]}`)
				}
			case "/api/v1/webhooks/fixture":
				if count == 1 && !interrupted {
					interrupted = true
					w.WriteHeader(503)
					return
				}
				if r.Header.Get("X-Crewship-Signature") == "" || r.Header.Get("Authorization") != "" {
					t.Error("invalid delivery authentication")
				}
				count++
				w.WriteHeader(400)
			default:
				t.Error("unexpected request")
				w.WriteHeader(404)
			}
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), root: "/ws", ws: "ws", dir: t.TempDir()}
		if _, err := p.webhookFailures(context.Background(), "example", "pipe"); err == nil || count != 1 {
			t.Fatal(err, count)
		}
		st, err := os.Stat(filepath.Join(p.dir, "example.json"))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0600 {
			t.Fatal("unsafe credentials")
		}
		for i := 0; i < 2; i++ {
			if id, err := p.webhookFailures(context.Background(), "example", "pipe"); err != nil || id != "hook" || count != 3 {
				t.Fatal(id, err, count)
			}
		}
	})
	t.Run("changed routine cannot start or supply evidence", func(t *testing.T) {
		expected := strings.Repeat("a", 64)
		hasHistory := false
		starts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "POST":
				var b struct {
					Hash string `json:"expected_definition_hash"`
				}
				if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Hash != expected {
					starts++
					t.Error("missing definition pin")
				}
				w.WriteHeader(409)
			case strings.HasSuffix(r.URL.Path, "/runs"):
				if hasHistory {
					fmt.Fprint(w, `[{"run_id":"other","pipeline_id":"pipe"}]`)
				} else {
					fmt.Fprint(w, "[]")
				}
			default:
				fmt.Fprint(w, `{"id":"other","pipeline_id":"pipe","status":"completed","outcome":"NEEDS_HUMAN","idempotency_key":"full-demo-human-review-v1","definition_hash":"other"}`)
			}
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), dir: t.TempDir()}
		if _, err := p.humanRun(context.Background(), "demo", "pipe", expected); err != opsHTTPError(409) {
			t.Fatal(err)
		}
		hasHistory = true
		if _, err := p.humanRun(context.Background(), "demo", "pipe", expected); err == nil || starts != 0 {
			t.Fatal(err, starts)
		}
	})
	t.Run("ambiguous paid submission cannot be repeated", func(t *testing.T) {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				fmt.Fprint(w, "[]")
				return
			}
			calls++
			w.WriteHeader(503)
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), dir: t.TempDir()}
		for i := 0; i < 2; i++ {
			if _, err := p.humanRun(context.Background(), "demo", "pipe", strings.Repeat("a", 64)); err == nil {
				t.Fatal("expected failure")
			}
		}
		if calls != 1 {
			t.Fatal(calls)
		}
	})
}
