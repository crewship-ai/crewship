package orchestrator

import (
	"strings"
	"testing"
)

// Every CLI adapter with MCP (Claude, Codex, Gemini, OpenCode, Droid) gets
// the crewship-memory server injected whenever the sidecar is up, so the
// agent-facing memory text must send writes through memory.write and
// memory.append_daily: only the tool goes through the revision check and the
// per-file lock other runs of the agent share. Direct file writes are named
// only as the fallback for a session where the tool is not offered (the
// sidecar was down, so injectMemoryMCP withheld it).
func TestRenderMemoryInstructions_WritesGoThroughTheMemoryTool(t *testing.T) {
	instr := renderMemoryInstructions("2026-08-01")
	for _, want := range []string{
		"memory.write tier=AGENT mode=append",
		"memory.append_daily",
		"memory.write tier=CREW",
		MemoryMCPServerName,
	} {
		if !strings.Contains(instr, want) {
			t.Errorf("memory instructions must name %q\n%s", want, instr)
		}
	}
	for _, stale := range []string{
		"Write lasting facts, preferences, and project context to: ~/.memory/AGENT.md",
		"Write daily session notes and decisions to: ~/.memory/daily/",
		"write important crew decisions to /crew/shared/.memory/CREW.md",
	} {
		if strings.Contains(instr, stale) {
			t.Errorf("memory instructions still tell the agent to edit the file directly: %q", stale)
		}
	}
	// The file fallback is stated, and only for a session without the tool.
	idx := strings.Index(instr, "~/.memory/AGENT.md")
	if idx < 0 {
		t.Fatalf("the fallback path for a session without the memory tool is missing\n%s", instr)
	}
	if !strings.Contains(instr[:idx], "no "+MemoryMCPServerName+" tools") {
		t.Errorf("the file path must be introduced as the fallback for a session without the tool\n%s", instr)
	}
}

// The system prompt's filesystem section points at the same tool, so the two
// blocks the agent reads do not disagree about how memory is written.
func TestSystemPrompt_MemoryLinePointsAtTheMemoryTool(t *testing.T) {
	line := ""
	for _, l := range strings.Split(crewshipSystemPreamble, "\n") {
		if strings.HasPrefix(l, "- ~/.memory/") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("system prompt has no ~/.memory/ line")
	}
	if !strings.Contains(line, "memory.write") {
		t.Errorf("the ~/.memory/ line must point at memory.write: %q", line)
	}
}

// Per adapter: an adapter that loads MCP tools is told to write through the
// memory tool; one that cannot (Cursor) gets the file paths, and is never
// pointed at a tool it does not have.
func TestBuildMemoryInstructions_PerAdapter(t *testing.T) {
	today := "2026-08-01"
	if len(adapterRegistry) < 5 {
		t.Fatalf("adapter registry has %d entries; expected every CLI adapter", len(adapterRegistry))
	}
	for name, a := range adapterRegistry {
		instr := buildMemoryInstructions(today, a.SupportsMCP())
		if a.SupportsMCP() {
			if !strings.Contains(instr, "memory.write tier=AGENT mode=append") {
				t.Errorf("%s loads MCP tools; its instructions must write through memory.write\n%s", name, instr)
			}
			continue
		}
		if strings.Contains(instr, "memory.write") || strings.Contains(instr, "memory.append_daily") {
			t.Errorf("%s loads no MCP tools; its instructions must not name the memory write tools\n%s", name, instr)
		}
		for _, want := range []string{"~/.memory/AGENT.md", "~/.memory/daily/" + today + ".md", "/crew/shared/.memory/CREW.md"} {
			if !strings.Contains(instr, want) {
				t.Errorf("%s: file-only instructions must name %q\n%s", name, want, instr)
			}
		}
	}
	if buildMemoryInstructions(today, false) == buildMemoryInstructions(today, true) {
		t.Error("the cache must keep the two variants apart")
	}
}
