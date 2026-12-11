package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

// startQueuedServer answers a first send the way the server does when the
// agent is busy and the client opted into queueing: 202, state queued, the
// queue item id, nothing saved yet.
func startQueuedServer(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agents":
			_, _ = w.Write([]byte(`[{"id":"` + versionsAgent + `","slug":"atlas"}]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chats/start"):
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"chat_id":"c_q","state":"queued","item_id":"cq_123","replayed":false,"attachments":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unexpected"}`))
		}
	}))
	t.Cleanup(srv.Close)
	saveCLIState(t)
	t.Setenv("CREWSHIP_SERVER", "")
	cliCfg = &cli.CLIConfig{Token: "fake-token", Workspace: "cabcdefghijklmnopqrs", Server: srv.URL}
}

// A queued answer (202) is a success: the machine output carries the state
// and the queue item id, the human output says the message is queued rather
// than "saved but not run".
func TestChatStart_QueuedAnswer(t *testing.T) {
	startQueuedServer(t)
	setFlag(t, chatStartCmd, "text", "Run when free")
	setFlag(t, chatStartCmd, "request-id", "queued-start-1")

	flagFormat = "json"
	out, err := captureStdout(t, func() error { return chatStartCmd.RunE(chatStartCmd, []string{"atlas"}) })
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("machine output %q: %v", out, err)
	}
	if got["state"] != "queued" || got["item_id"] != "cq_123" || got["chat_id"] != "c_q" {
		t.Fatalf("machine output = %v", got)
	}
	if _, has := got["message_id"]; has {
		t.Fatalf("a queued start has no saved message yet: %v", got)
	}

	flagFormat = "table"
	human, err := captureStderrCov(t, func() error { return chatStartCmd.RunE(chatStartCmd, []string{"atlas"}) })
	if err != nil {
		t.Fatalf("RunE human: %v", err)
	}
	if !strings.Contains(human, "queued (cq_123)") || strings.Contains(human, "did not run it") {
		t.Fatalf("human output = %q", human)
	}
}
