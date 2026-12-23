package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func runArtifactCommand(in string, args ...string) error {
	cmd := newPageArtifactCommand()
	cmd.PersistentPreRun = rootCmd.PersistentPreRun
	cmd.SetIn(strings.NewReader(in))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestPageArtifactFormSendAndDataDelete(t *testing.T) {
	stub := pageStub(t)
	const form, row = "/api/v1/pages/demo/artifact/forms/new-visit", "/api/v1/pages/demo/artifact/data/visits/f-1"
	stub.OnPost(form, func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`{"id":"f-1","repeated":false}`), "application/json"
	})
	stub.OnDelete(row, func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`{"deleted":true}`), "application/json"
	})
	if err := runArtifactCommand(`{"house":"Lake","people":4,"done":true}`, "form", "send", "demo", "new-visit", "--version", "3", "--key", "visit-2026-12-20", "--file", "-"); err != nil {
		t.Fatal(err)
	}
	if err := runArtifactCommand("", "data", "delete", "demo", "visits", "f-1", "--version", "3", "--if-version", "1"); err != nil {
		t.Fatal(err)
	}
	sent, deleted := stub.CallsFor("POST", form), stub.CallsFor("DELETE", row)
	if len(sent) != 1 || len(deleted) != 1 || !strings.Contains(deleted[0].Query, "version=3") || !strings.Contains(deleted[0].Query, "if_version=1") {
		t.Fatalf("sent %d, deleted %v", len(sent), deleted)
	}
	var body struct {
		Version int
		Key     string
		Values  map[string]any
	}
	if err := json.Unmarshal(sent[0].Body, &body); err != nil || body.Version != 3 || body.Key != "visit-2026-12-20" || body.Values["house"] != "Lake" || body.Values["people"] != 4.0 || body.Values["done"] != true {
		t.Fatalf("%s %v", sent[0].Body, err)
	}
}

func TestPageArtifactFormIsNotForAgentRuns(t *testing.T) {
	stub := pageStub(t)
	t.Setenv("CREWSHIP_AGENT_TOKEN", "agtv2.synthetic")
	for _, args := range [][]string{
		{"form", "send", "demo", "new-visit", "--version", "3", "--key", "visit-2026-12-20", "--file", "-"},
		{"data", "delete", "demo", "visits", "f-1", "--version", "3", "--if-version", "1"},
	} {
		if err := runArtifactCommand(`{"house":"Lake"}`, args...); err == nil || !strings.Contains(err.Error(), "unavailable to an agent run") {
			t.Errorf("%v: %v", args[:2], err)
		}
	}
	if len(stub.Calls()) != 0 {
		t.Error("an agent run reached the server as a person")
	}
}
