package orchestrator

import (
	"strings"
	"testing"
)

// A missing tool does not make direct writes safe. Only adapters that
// cannot load MCP tools use the file-only instructions.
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
	if strings.Contains(instr, "~/.memory/") || !strings.Contains(instr, "unavailable or refuses a write") || !strings.Contains(instr, "note was not saved") {
		t.Errorf("an unavailable memory tool must lead to a visible failure without a file fallback: %s", instr)
	}
}

// The system prompt's filesystem section points at the same tool, so the two
// blocks the agent reads do not disagree about how memory is written.
func TestSystemPrompt_MemoryLinePointsAtTheMemoryTool(t *testing.T) {
	if strings.Contains(crewshipSystemPreamble, "append to the files directly") || !strings.Contains(crewshipSystemPreamble, "Never bypass a missing tool") {
		t.Error("the system prompt must not recommend a file fallback for a missing memory tool")
	}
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
			if !strings.Contains(instr, "memory.write tier=AGENT mode=append") || strings.Contains(instr, "~/.memory/") {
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
