package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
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

func TestWebhookFireRedactsUntrustedErrors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, exit int
		body         string
	}{
		{"url", 0, cli.ExitValidation, ""},
		{"text", 502, cli.ExitServer, "upstream /private-target unavailable"},
		{"json", 502, cli.ExitServer, `{"error":"private-target","path":"/private-target"}`},
		{"conflict", 409, cli.ExitConflict, `{"detail":"private-target"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Crewship-Event-ID") != "recover-123" {
					t.Error("wrong delivery ID")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			target := server.URL + "/private-target"
			if tc.status == 0 {
				target += "%zz"
			}
			out, err := runReliabilityCLI(t, t.TempDir()+"/config.yaml", "-f", "json", "routine", "webhooks", "fire", target, "--secret", "fixture-signature", "--body", "{}", "--delivery-id", "recover-123")
			var envelope cli.ErrorEnvelope
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.exit || strings.Contains(out, "private-target") || strings.Contains(out, "fixture-signature") {
				t.Fatal("unsafe or unexpected failure")
			}
			if json.Unmarshal([]byte(out), &envelope) != nil || envelope.Error.Status != tc.status || envelope.Error.ExitCode != tc.exit {
				t.Fatal("missing machine-readable status")
			}
			if tc.status == 502 && !strings.Contains(envelope.Error.Message, "--delivery-id recover-123") {
				t.Fatal("delivery ID missing")
			}
		})
	}
}
