package orchestrator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

func TestWithoutMemoryWithholdsMemory(t *testing.T) {
	req := AgentRunRequest{MemoryEnabled: true, UserMessage: "hi"}.WithoutMemory()
	if req.MemoryEnabled || !req.withoutMemory {
		t.Fatalf("memory still on: enabled %v withheld %v", req.MemoryEnabled, req.withoutMemory)
	}
	if req.UserMessage != "hi" || req.SkipConvHistory || req.strictContentPrivacy {
		t.Fatal("the chat itself changed")
	}
	ctx := req.memoryContext(context.Background())
	// A withheld run never probes the sidecar (a nil provider would panic) and
	// gets no crewship-memory server.
	if memorySinkReady(ctx, nil, "container") {
		t.Fatal("the memory sink is ready for a withheld run")
	}
	out, err := injectMemoryMCPIntoClaudeJSON(`{"mcpServers":{}}`, "agent", memorySinkReady(ctx, nil, "container"))
	if err != nil || strings.Contains(out, MemoryMCPServerName) {
		t.Fatalf("memory MCP offered: %s %v", out, err)
	}
	if specs := injectMemoryMCP(nil, "agent", memorySinkReady(ctx, nil, "container")); len(specs) != 0 {
		t.Fatalf("memory MCP spec offered: %+v", specs)
	}
	if memoryWithheld(AgentRunRequest{}.memoryContext(context.Background())) {
		t.Fatal("an ordinary run is withheld")
	}
}

// A run without a person that may reach artifacts gets nothing somebody wrote
// to the agent's or the crew's memory; the same run without that access does.
func TestAnArtifactRunReadsNoMemory(t *testing.T) {
	const slug = "agent-1"
	mc := mockContainerForMemory(map[string]string{
		"/crew/agents/" + slug + "/.memory/AGENT.md": "agent-note-canary\n",
		memory.ContainerCrewMemoryRoot + "/CREW.md":  "crew-note-canary\n",
		"/crew/agents/" + slug + "/.memory/pins.md":  "pin-canary\n",
	})
	o := New(mc, newMemState(), covQuietLogger())
	recaller := &privacyRecaller{}
	o.SetEpisodicRecall(recaller)
	base := covRunReq()
	base.ContainerID, base.AgentSlug, base.CrewID, base.CrewSlug, base.MemoryEnabled = "c1", slug, "crew1", "alpha", true
	for capability, want := range map[string]bool{"": true, "urcv1.x": false} {
		recaller.calls = 0
		req := base.WithArtifactRun(capability)
		if req.ArtifactRunCapability != capability {
			t.Fatal("the capability was not handed over")
		}
		if err := o.assembleSystemPrompt(t.Context(), &req); err != nil {
			t.Fatal(err)
		}
		prompt := req.SystemPrompt + req.UserMessage
		for _, canary := range []string{"agent-note-canary", "crew-note-canary", "pin-canary"} {
			if strings.Contains(prompt, canary) != want {
				t.Fatalf("capability %q: %s in the prompt, want %v", capability, canary, want)
			}
		}
		if (recaller.calls != 0) != want {
			t.Fatalf("capability %q: recalled %d times", capability, recaller.calls)
		}
	}
}

func TestCrewServiceMemorySurvivesRunRestrictions(t *testing.T) {
	base := AgentRunRequest{CrewID: "crew", AgentSlug: "alpha", MemoryEnabled: true, sidecarHealthy: true}
	for name, req := range map[string]AgentRunRequest{
		"attached": base.WithoutMemory(),
		"headless": base.WithArtifactRun("urcv1.test"),
		"private":  base.WithStrictContentPrivacy().WithStrictContentPrivacy(),
	} {
		t.Run(name, func(t *testing.T) {
			if cfg := crewServiceMemory(req); cfg == nil || !cfg.Enabled || cfg.CrewMemoryPath != memory.ContainerCrewMemoryRoot {
				t.Fatalf("shared service lost memory: %+v", cfg)
			}
			if memorySinkReady(req.sidecarContext(t.Context()), nil, "container") {
				t.Fatal("restricted run received memory tools")
			}
		})
	}
}

func TestRunMemoryRevisionSurvivesHostRestart(t *testing.T) {
	path := t.TempDir() + "/state.db"
	state := openRunState(t, path)
	raw, err := json.Marshal(RunState{ID: "run", WorkspaceID: "ws", AgentID: "alpha", MemoryAllowed: true, MemoryRevision: 3, Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	for id, data := range map[string][]byte{"run": raw, "old": []byte(`{"id":"old","workspace_id":"ws","agent_id":"alpha","memory_allowed":true}`), "legacy": []byte(`{"id":"legacy","workspace_id":"ws","agent_id":"alpha"}`)} {
		if err := state.Set(t.Context(), "agent_runs", id, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	o := New(&mockContainer{}, openRunState(t, path), covQuietLogger())
	for id, want := range map[string]int64{"run": 3, "old": 0, "legacy": 0} {
		if got, err := o.RunMemoryRevision(t.Context(), "ws", "alpha", id); err != nil || got != want {
			t.Fatalf("%s revision = %d, %v", id, got, err)
		}
	}
	for _, id := range []string{"run", "missing"} {
		if revision, err := o.RunMemoryRevision(t.Context(), "ws", "beta", id); revision != 0 || err == nil {
			t.Fatalf("unknown identity %s = %v %v", id, revision, err)
		}
	}
}

func TestCrewMemoryPrepExcludesDisabledAgents(t *testing.T) {
	cfg := crewServiceMemory(AgentRunRequest{CrewID: "crew", AgentSlug: "alpha", CrewMembers: []CrewMember{{Slug: "beta", MemoryEnabled: true}, {Slug: "gamma"}}})
	if cfg == nil || !cfg.SkipAgentIndex {
		t.Fatal("disabled boot agent would be indexed")
	}
	paths := memoryPrepPaths(cfg, []SidecarCrewMember{{Slug: "beta"}, {Slug: "gamma", SkipMemoryPrep: true}})
	if len(paths) != 2 || paths[0] != memory.ContainerCrewMemoryRoot || paths[1] != "/crew/agents/beta/.memory" {
		t.Fatalf("prepared paths: %q", paths)
	}
}
