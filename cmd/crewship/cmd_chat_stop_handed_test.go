package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestChatStopHanded(t *testing.T) {
	saveCLIState(t)
	var called string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = r.Method + " " + r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "on-issue") {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"This work belongs to QA-1. Stop the issue instead."}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"a_1","status":"RUNNING","stopping":true}`))
	}))
	t.Cleanup(srv.Close)
	cliCfg = &cli.CLIConfig{Server: srv.URL, Token: "fake", Workspace: "ws-1"}
	flagFormat = "json"

	out, err := captureStdoutCovCli10(t, func() error {
		return chatStopHandedCmd.RunE(chatStopHandedCmd, []string{"a_1"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if called != "POST /api/v1/assignments/a_1/stop" {
		t.Errorf("request = %q", called)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["id"] != "a_1" || got["stopping"] != true {
		t.Errorf("output = %q, %v", out, err)
	}
	if err := chatStopHandedCmd.RunE(chatStopHandedCmd, []string{"on-issue"}); err == nil || !strings.Contains(err.Error(), "QA-1") {
		t.Errorf("work of an issue: %v", err)
	}
}
