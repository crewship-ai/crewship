package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

// The server tells setting an address from removing it by the method alone.
func TestPageArtifactAddressSendsItsMethod(t *testing.T) {
	stub := pageStub(t)
	const route = "/api/v1/pages/demo/artifact/address"
	answer := func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`{"name":"","url":"","earlier":[]}`), "application/json"
	}
	stub.OnPut(route, answer)
	stub.OnDelete(route, answer)
	for _, args := range [][]string{{"address", "set", "demo", "sales-2026"}, {"address", "remove", "demo"}} {
		cmd := newPageArtifactCommand()
		cmd.PersistentPreRun = rootCmd.PersistentPreRun
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	set, removed := stub.CallsFor("PUT", route), stub.CallsFor("DELETE", route)
	if len(set) != 1 || len(removed) != 1 {
		t.Fatalf("PUT %d times and DELETE %d times, want one of each", len(set), len(removed))
	}
	var body map[string]any
	if err := json.Unmarshal(set[0].Body, &body); err != nil || body["name"] != "sales-2026" || body["reassign"] != false {
		t.Fatalf("set sent %s (%v)", set[0].Body, err)
	}
}
