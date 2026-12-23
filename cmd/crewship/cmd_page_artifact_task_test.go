package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestPageArtifactTaskSet(t *testing.T) {
	stub := pageStub(t)
	const task = "/api/v1/pages/demo/artifact/tasks/to-do/plant-hedge"
	stub.OnPut(task, func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`{"done":true,"changed":true}`), "application/json"
	})
	for _, done := range []string{"--done", "--done=false"} {
		if err := runArtifactCommand("", "task", "set", "demo", "to-do", "plant-hedge", "--version", "3", done); err != nil {
			t.Fatal(err)
		}
	}
	if err := runArtifactCommand("", "task", "set", "demo", "to-do", "plant-hedge", "--version", "3"); err == nil {
		t.Error("a state that was not named was sent")
	}
	sent := stub.CallsFor("PUT", task)
	if len(sent) != 2 || !strings.Contains(string(sent[0].Body), `"done":true`) || !strings.Contains(string(sent[1].Body), `"done":false`) || !strings.Contains(string(sent[0].Body), `"version":3`) {
		t.Fatalf("%d requests", len(sent))
	}
	t.Setenv("CREWSHIP_AGENT_TOKEN", "agtv2.synthetic")
	if err := runArtifactCommand("", "task", "set", "demo", "to-do", "plant-hedge", "--version", "3", "--done"); err == nil || !strings.Contains(err.Error(), "unavailable to an agent run") {
		t.Errorf("an agent run: %v", err)
	}
}
