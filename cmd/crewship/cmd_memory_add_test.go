package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

func TestMemoryAdd_PostsTheEntryToTheAgentRoute(t *testing.T) {
	const agentID = "cmemaddagent00000000001"
	s := clitest.NewStubServer()
	defer s.Close()
	s.OnGet("/api/v1/agents/"+agentID, clitest.JSONResponse(200, map[string]any{"id": agentID, "slug": "martin"}))
	var sent map[string]string
	s.OnPost("/api/v1/agents/"+agentID+"/memory/entries", func(r *http.Request, body []byte) (int, []byte, string) {
		_ = json.Unmarshal(body, &sent)
		out, _ := json.Marshal(map[string]any{"scope": "crew", "file": "CREW.md", "entry": "Report amounts in CZK", "revision": 4, "mutation_id": "m1"})
		return http.StatusCreated, out, "application/json"
	})
	covSetupCli10(t, s.URL())
	for name, value := range map[string]string{"agent": agentID, "scope": "crew", "operation-id": "op-7"} {
		if err := memoryAddCmd.Flags().Set(name, value); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = memoryAddCmd.Flags().Set("agent", "")
		_ = memoryAddCmd.Flags().Set("scope", "agent")
		_ = memoryAddCmd.Flags().Set("operation-id", "")
	})
	memoryAddCmd.SetContext(context.Background())

	flagFormat = "json"
	out, err := captureStdoutCovCli10(t, func() error {
		return memoryAddCmd.RunE(memoryAddCmd, []string{"  Report amounts in CZK "})
	})
	if err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if sent["text"] != "Report amounts in CZK" || sent["scope"] != "crew" || sent["operation_id"] != "op-7" {
		t.Fatalf("request body = %v", sent)
	}
	var res memoryEntryResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.File != "CREW.md" || res.Revision != 4 {
		t.Fatalf("output %q (%v)", out, err)
	}
}

func TestMemoryAdd_RefusesWithoutAgentOrWithABadScope(t *testing.T) {
	t.Cleanup(func() {
		_ = memoryAddCmd.Flags().Set("agent", "")
		_ = memoryAddCmd.Flags().Set("scope", "agent")
	})
	if err := memoryAddCmd.RunE(memoryAddCmd, []string{"x"}); err == nil || !strings.Contains(err.Error(), "--agent") {
		t.Fatalf("no agent: %v", err)
	}
	_ = memoryAddCmd.Flags().Set("agent", "martin")
	_ = memoryAddCmd.Flags().Set("scope", "workspace")
	if err := memoryAddCmd.RunE(memoryAddCmd, []string{"x"}); err == nil || !strings.Contains(err.Error(), "--scope") {
		t.Fatalf("bad scope: %v", err)
	}
}
