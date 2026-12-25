package manifest

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/manifest/kinds"
)

func TestApplyCrewMetadata(t *testing.T) {
	meta := Metadata{Description: "from metadata", Icon: "code", Color: "blue"}

	spec := CrewSpec{}
	if got := applyCrewMetadata(meta, &spec); len(got) != 0 {
		t.Errorf("conflicts = %v for an empty spec", got)
	}
	if spec.Description != "from metadata" || spec.Icon != "code" || spec.Color != "blue" {
		t.Errorf("metadata not used: %+v", spec)
	}

	spec = CrewSpec{Description: "from spec", Icon: "code"}
	if got := applyCrewMetadata(meta, &spec); !reflect.DeepEqual(got, []string{"description"}) {
		t.Errorf("conflicts = %v, want description only", got)
	}
	if spec.Description != "from metadata" {
		t.Errorf("description = %q, metadata wins", spec.Description)
	}

	spec = CrewSpec{Description: "from spec", Icon: "zap", Color: "red"}
	if got := applyCrewMetadata(Metadata{}, &spec); len(got) != 0 || spec.Description != "from spec" || spec.Icon != "zap" || spec.Color != "red" {
		t.Errorf("empty metadata changed the spec: %+v, conflicts %v", spec, got)
	}
}

func TestMCPPatch_SaysWhatChanges(t *testing.T) {
	str := func(s string) *string { return &s }
	on, off := true, false
	full := MCPServer{Args: []string{"-y", "pkg"}, EnvMapping: map[string]string{"TOKEN": "GH_TOKEN"}}
	same := MCPServerResponse{ArgsJSON: str(`["-y", "pkg"]`), EnvJSON: str(`{"TOKEN": "${GH_TOKEN}"}`)}
	cases := []struct {
		name   string
		stored MCPServerResponse
		server MCPServer
		patch  map[string]any
		notes  []string
		lost   []string
	}{
		{name: "nothing", stored: same, server: full, patch: map[string]any{}},
		{name: "empty server", server: full,
			patch: map[string]any{"args_json": `["-y","pkg"]`, "env_json": `{"TOKEN":"${GH_TOKEN}"}`},
			notes: []string{"changes args", "adds variable TOKEN"}},
		{name: "stored null", stored: MCPServerResponse{EnvJSON: str("null")}, server: MCPServer{EnvMapping: full.EnvMapping},
			patch: map[string]any{"env_json": `{"TOKEN":"${GH_TOKEN}"}`}, notes: []string{"adds variable TOKEN"}},
		{name: "another reference", stored: MCPServerResponse{EnvJSON: str(`{"TOKEN":"${OLD}"}`)}, server: MCPServer{EnvMapping: full.EnvMapping},
			patch: map[string]any{"env_json": `{"TOKEN":"${GH_TOKEN}"}`}, notes: []string{"replaces the value of TOKEN"}},
		{name: "a value entered by hand", stored: MCPServerResponse{EnvJSON: str(`{"TOKEN":"typed-by-hand","EXTRA":"also-by-hand"}`)},
			server: MCPServer{EnvMapping: full.EnvMapping},
			patch:  map[string]any{"env_json": `{"EXTRA":"also-by-hand","TOKEN":"${GH_TOKEN}"}`},
			notes:  []string{"replaces the value of TOKEN", "keeps variable EXTRA, which is not in the manifest"},
			lost:   []string{"TOKEN"}},
		{name: "env_mapping and args left out", stored: same, server: MCPServer{Args: []string{}}, patch: map[string]any{},
			notes: []string{"keeps variable TOKEN, which is not in the manifest", "keeps its args, the manifest sets none"}},
		{name: "on", server: MCPServer{Enabled: &on}, patch: map[string]any{"enabled": true}, notes: []string{"turns it on"}},
		{name: "off", stored: MCPServerResponse{Enabled: true, Command: str("a")}, server: MCPServer{Enabled: &off, Command: "b"},
			patch: map[string]any{"enabled": false, "command": "b"}, notes: []string{"turns it off", "changes command"}},
		// A role that sees placeholders must not write them back or report drift.
		{name: "redacted", stored: MCPServerResponse{ArgsJSON: str(`["[redacted]","[redacted]"]`), EnvJSON: str(`{"TOKEN":"[redacted]"}`)}, server: full,
			patch: map[string]any{}, notes: []string{"args, env_mapping not compared: your role cannot read it"}},
		// What shows of a hidden value is compared. The placeholder in the patch
		// makes the server refuse it, should it ever be sent.
		{name: "redacted, another name", stored: MCPServerResponse{EnvJSON: str(`{"OLD":"[redacted]"}`)}, server: MCPServer{EnvMapping: full.EnvMapping},
			patch: map[string]any{"env_json": `{"OLD":"[redacted]","TOKEN":"${GH_TOKEN}"}`},
			notes: []string{"adds variable TOKEN", "keeps variable OLD, which is not in the manifest"}},
		{name: "redacted, more args", stored: MCPServerResponse{ArgsJSON: str(`["[redacted]"]`)}, server: MCPServer{Args: full.Args},
			patch: map[string]any{"args_json": `["-y","pkg"]`}, notes: []string{"changes args"}},
		{name: "redacted, another host", stored: MCPServerResponse{Endpoint: str("https://a.example.com/mcp?key=[redacted]")}, server: MCPServer{Endpoint: "https://b.example.com/mcp?key=1"},
			patch: map[string]any{"endpoint": "https://b.example.com/mcp?key=1"}, notes: []string{"changes endpoint"}},
		{name: "redacted, same address", stored: MCPServerResponse{Endpoint: str("https://[redacted]@a.example.com/[redacted]/mcp?a=[redacted]&b=[redacted]#[redacted]")},
			server: MCPServer{Endpoint: "https://u:p@a.example.com/s3cret@1&2/mcp?b=2&a=1#x/y"}, patch: map[string]any{}, notes: []string{"endpoint not compared: your role cannot read it"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch, notes, lost, unread := mcpPatch(&tc.stored, &tc.server)
			if !reflect.DeepEqual(patch, tc.patch) || !reflect.DeepEqual(notes, tc.notes) || !reflect.DeepEqual(lost, tc.lost) {
				t.Errorf("patch = %v, notes = %q, lost = %q", patch, notes, lost)
			}
			if want := strings.Contains(strings.Join(notes, " "), "not compared"); unread != want {
				t.Errorf("not compared = %v, want %v", unread, want)
			}
			if strings.Contains(strings.Join(append(notes, lost...), " "), "by-hand") {
				t.Errorf("a stored value is in the plan: %q %q", notes, lost)
			}
		})
	}
}

// A MANAGER may create an MCP server but not change one; the plan has to say
// so before anything is written.
func TestBuildPlan_MCPChangeNeedsAdmin(t *testing.T) {
	b, err := Load([]byte(`
apiVersion: crewship/v1
kind: Crew
metadata: {name: T, slug: t}
spec:
  credentials: [{env: GH_TOKEN, provider: GITHUB, type: CLI_TOKEN}]
  mcp_servers:
    - {name: gh, transport: stdio, command: run, env_mapping: {TOKEN: GH_TOKEN}}
  agents: [{slug: a, name: A}]
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		role, servers string
		refused       bool
	}{
		{"MANAGER", `[{"id":"m1","name":"gh","transport":"stdio","command":"other","enabled":true}]`, true},
		{"MANAGER", `[{"id":"m1","name":"gh","transport":"stdio","command":"run","enabled":true,"env_json":"{\"TOKEN\":\"[redacted]\"}"},{"id":"m2","name":"gone","transport":"stdio"}]`, true},
		{"MANAGER", `[]`, false},
		{"ADMIN", `[{"id":"m1","name":"gh","transport":"stdio","command":"run","enabled":true,"env_json":"{\"TOKEN\":\"typed-by-hand\"}"}]`, false},
	} {
		stub := newCovStub()
		stub.on("GET", "/api/v1/crews", 200, `[{"id":"c1","slug":"t","name":"T"}]`)
		stub.on("GET", "/api/v1/credentials", 200, `[]`)
		stub.on("GET", "/api/v1/crews/c1/integrations", 200, tc.servers)
		stub.on("GET", "/api/v1/agents?crew_id=c1", 200, `[]`)
		stub.on("GET", "/api/v1/workspaces/"+stub.GetWorkspaceID(), 200, `{"currentUserRole":"`+tc.role+`"}`)
		plan, err := BuildPlan(context.Background(), NewClient(stub), b, Options{Mode: ApplyUpsert})
		if err != nil {
			t.Fatal(err)
		}
		if (plan.Refusal != nil) != tc.refused || tc.refused && !strings.Contains(plan.Refusal.Error(), "OWNER or ADMIN role; yours is MANAGER") {
			t.Errorf("%s with %s: %v", tc.role, tc.servers, plan.Refusal)
		}
		if tc.role == "ADMIN" {
			warnings := strings.Join(plan.Warnings, "\n")
			if !strings.Contains(warnings, `"t/gh"`) || !strings.Contains(warnings, "TOKEN") || !strings.Contains(warnings, "lost") ||
				strings.Contains(warnings+plan.Render(), "typed-by-hand") {
				t.Errorf("warnings = %s\nplan = %s", warnings, plan.Render())
			}
		}
	}
}

func TestCredentialKeeps(t *testing.T) {
	str := func(s string) *string { return &s }
	existing := &CredentialResponse{Type: "API_KEY", Provider: "GITHUB", AccountLabel: str("Old"), Description: str("Same")}
	if got := credentialKeeps(existing, &Credential{Type: "API_KEY", Provider: "github", Description: "Same"}); len(got) != 0 {
		t.Errorf("equal credential keeps %v", got)
	}
	got := credentialKeeps(existing, &Credential{Type: "CLI_TOKEN", Provider: "GITLAB", Label: "New"})
	if !reflect.DeepEqual(got, []string{"type", "provider", "label"}) {
		t.Errorf("keeps = %v", got)
	}
}

// An update caused by one field must not reset what the manifest leaves out.
func TestAgentUpdate_KeepsUndeclaredRoleAndTimeout(t *testing.T) {
	b, err := Load([]byte(`
apiVersion: crewship/v1
kind: Crew
metadata: {name: T, slug: t}
spec:
  agents:
    - {slug: a, name: New name}
`))
	if err != nil {
		t.Fatal(err)
	}
	stub := newCovStub()
	stub.on("GET", "/api/v1/crews", 200, `[{"id":"c1","slug":"t","name":"T"}]`)
	stub.on("GET", "/api/v1/credentials", 200, `[]`)
	stub.on("GET", "/api/v1/crews/c1/integrations", 200, `[]`)
	stub.on("GET", "/api/v1/agents?crew_id=c1", 200, `[{"id":"a1","slug":"a","name":"Old","agent_role":"LEAD","timeout_seconds":3600,"system_prompt":"Kept."}]`)
	stub.on("GET", "/api/v1/agents/a1/skills", 200, `[]`)
	stub.on("GET", "/api/v1/agents/a1/credentials", 200, `[]`)
	stub.on("PATCH", "/api/v1/agents/a1", 200, `{"id":"a1"}`)
	plan, err := BuildPlan(context.Background(), NewClient(stub), b, Options{Mode: ApplyUpsert})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range plan.Items {
		if item.Kind == "agent" {
			if err := item.exec(context.Background(), NewClient(stub), Options{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	patch := stub.calls[len(stub.calls)-1]
	if patch.Method != "PATCH" || patch.Body["name"] != "New name" {
		t.Fatalf("last call = %+v", patch)
	}
	for _, key := range []string{"agent_role", "timeout_seconds", "system_prompt"} {
		if value, sent := patch.Body[key]; sent {
			t.Errorf("the update resets %s to %v", key, value)
		}
	}
}

func TestRoutineWarnings_WebhookOptionsWithoutEffect(t *testing.T) {
	off := false
	doc := &kinds.RoutineDocument{}
	doc.Spec.Webhook = &kinds.RoutineWebhook{Enabled: true}
	if got := routinePlanWarnings(doc); len(got) != 0 {
		t.Errorf("warnings = %v", got)
	}
	doc.Spec.Webhook.RequireToken, doc.Spec.Webhook.TokenEnvRef = &off, "TOKEN"
	if got := routinePlanWarnings(doc); len(got) != 2 {
		t.Errorf("warnings = %v, want one for each option", got)
	}
}
