package main

import (
	"bytes"
	"net/http"
	"testing"
)

func TestPageArtifactContentAccessNamesTheAgent(t *testing.T) {
	stub := pageStub(t)
	const route = "/api/v1/pages/garden/artifact/content-access"
	var asked string
	answer := func(r *http.Request, _ []byte) (int, []byte, string) {
		asked = r.URL.Query().Get("agent_id")
		return 200, []byte(`{"can_allow":false,"agents":[],"ended":[]}`), "application/json"
	}
	stub.OnGet(route, answer)
	stub.OnDelete(route, answer)
	for _, args := range [][]string{{"content-access", "list", "garden"}, {"content-access", "remove", "garden", "agent-1"}} {
		cmd := newPageArtifactCommand()
		cmd.PersistentPreRun = rootCmd.PersistentPreRun
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(stub.CallsFor("GET", route)) != 1 || len(stub.CallsFor("DELETE", route)) != 1 || asked != "agent-1" {
		t.Fatalf("removed %q", asked)
	}
}
