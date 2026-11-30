package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", "ws"), root: "/ws", ws: "ws", dir: t.TempDir()}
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
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", "ws"), dir: t.TempDir()}
		for i := 0; i < 2; i++ {
			if _, err := p.humanRun(context.Background(), "demo", "pipe"); err == nil {
				t.Fatal("expected failure")
			}
		}
		if calls != 1 {
			t.Fatal(calls)
		}
	})
}
