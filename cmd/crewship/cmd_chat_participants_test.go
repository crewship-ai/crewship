package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

// The server refuses to add people to a chat that has to stay private. The
// person reads why, and does not read that somebody was added.
func TestChatParticipantsAdd_SaysWhyItWasRefused(t *testing.T) {
	const reason = "This chat was used for a private artifact, so nobody can be added to it."
	asked := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"` + reason + `"}`))
	}))
	defer srv.Close()
	saveCLIState(t)
	t.Setenv("CREWSHIP_SERVER", "") // shell env must not re-target the mock
	cliCfg = &cli.CLIConfig{Token: "fake-token", Workspace: "cabcdefghijklmnopqrs", Server: srv.URL}

	err := chatParticipantsAddCmd.RunE(chatParticipantsAddCmd, []string{"c_abc123", "usr_42"})
	if err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("error = %v, want the reason of the server", err)
	}
	if asked != "POST /api/v1/chats/c_abc123/participants" {
		t.Errorf("asked %q", asked)
	}
}
