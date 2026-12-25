package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestWebhookFireUncertainDelivery(t *testing.T) {
	for _, tc := range []struct{ name, profile, id string }{
		{"lost", "crewship", ""}, {"truncated", "github", "original-id"}, {"empty", "crewship", ""}, {"invalid", "github", ""}, {"oversize", "crewship", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				header := "X-Crewship-Event-ID"
				if tc.profile == "github" {
					header = "X-GitHub-Delivery"
				}
				ids <- r.Header.Get(header)
				if tc.name == "lost" {
					panic(http.ErrAbortHandler)
				}
				body := `{"status":"PENDING","run_id":"run","delivery_id":"receipt"}`
				switch tc.name {
				case "truncated":
					w.Header().Set("Content-Length", "512")
				case "empty":
					body = "{}"
				case "invalid":
					body = "{"
				case "oversize":
					body += strings.Repeat(" ", 65536)
				}
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			cmd := &cobra.Command{}
			for k, v := range map[string]string{"secret": "test-signature", "body": "{}", "base-url": server.URL, "profile": tc.profile, "delivery-id": tc.id, "event": "pull_request"} {
				cmd.Flags().String(k, v, "")
			}
			err := routineWebhooksFireCmd.RunE(cmd, []string{"private-target"})
			var id string
			select {
			case id = <-ids:
			default:
				t.Fatal("request did not reach webhook")
			}
			if id == "" || err == nil || !strings.Contains(err.Error(), "--delivery-id") || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "same body") || strings.Contains(err.Error(), "github:") || strings.Contains(err.Error(), "private-target") {
				t.Fatal("missing safe retry instructions")
			}
		})
	}
}
