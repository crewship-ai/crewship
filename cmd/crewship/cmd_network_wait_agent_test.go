package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNetworkWaitCommandSendsTheRunTokenItself(t *testing.T) {
	var gotAuth string
	var gotBody map[string]string
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/run/network-wait" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"waiting_for_network","request_id":"r1"}`))
	}))
	defer sidecar.Close()
	t.Setenv("CREWSHIP_AGENT_TOKEN", "agtv2.run-token")

	cmd := newNetworkWaitCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--host", "example.com", "--sidecar", sidecar.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("network-wait: %v", err)
	}
	if gotAuth != "Bearer agtv2.run-token" {
		t.Fatalf("Authorization = %q, want the run token from the environment", gotAuth)
	}
	if gotBody["host"] != "example.com" || len(gotBody) != 1 {
		t.Fatalf("body = %v", gotBody)
	}
}

func TestNetworkWaitCommandRefusesBadInput(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "agtv2.run-token")
	for _, args := range [][]string{
		{},
		{"--host", "a.example", "--request-id", "r1"},
		{"--host", "a.example/path"},
		{"--host", "a.example", "--sidecar", "http://example.com:9119"},
	} {
		cmd := newNetworkWaitCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
	t.Setenv("CREWSHIP_AGENT_TOKEN", "")
	cmd := newNetworkWaitCommand()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--host", "a.example"})
	if err := cmd.Execute(); err == nil {
		t.Error("ran without a run token")
	}
}
