package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestAuditResealStatusCLIReadsWorkspaceChains(t *testing.T) {
	saveCLIState(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v1/workspaces") {
			_, _ = w.Write([]byte(`{"id":"cabcdefghijklmnopqrs","slug":"cabcdefghijklmnopqrs","name":"Ops"}`))
			return
		}
		if r.Method != "GET" || r.URL.Path != "/api/v1/audit/reseal-status" {
			t.Errorf("reseal-status sent %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"workspace_id":"cabcdefghijklmnopqrs","workspace_name":"Ops",
"workspace":{"needs_reseal":true,"reason":"chain_integrity","tail_seq":42,"can_reseal":false},
"instance":{"needs_reseal":false,"tail_seq":9,"can_reseal":true}}`))
	}))
	defer server.Close()
	cliCfg = &cli.CLIConfig{Token: "synthetic-unit-token", Server: server.URL, Workspace: "cabcdefghijklmnopqrs"}
	flagWorkspace = ""
	cmd := newAuditResealStatusCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Workspace Ops audit chain: needs a new segment (chain_integrity); tail sequence 42",
		"Ask the OWNER to start a new segment.",
		"Instance audit chain: admits new entries; tail sequence 9",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}
